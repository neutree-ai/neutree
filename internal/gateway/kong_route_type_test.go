package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/kong/go-kong/kong"
	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/icp/state"
	"github.com/neutree-ai/neutree/internal/utils"
	"github.com/neutree-ai/neutree/pkg/storage"
	storagemocks "github.com/neutree-ai/neutree/pkg/storage/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// NEU-633: an endpoint whose engine ships its own model (e.g. Flex) may have
// a nil Spec.Model. getEndpointRouteType must fall back to the default route
// type instead of dereferencing it.
func TestGetEndpointRouteType_NilModel(t *testing.T) {
	ep := &v1.Endpoint{
		Spec: &v1.EndpointSpec{
			Engine: &v1.EndpointEngineSpec{Engine: "flex", Version: "1.0.0"},
		},
	}

	assert.Equal(t, v1.RouteTypeChatCompletions, getEndpointRouteType(ep))
}

func TestGetEndpointRouteType_ByTask(t *testing.T) {
	tests := []struct {
		task     string
		expected string
	}{
		{v1.TextGenerationModelTask, v1.RouteTypeChatCompletions},
		{v1.TextEmbeddingModelTask, v1.RouteTypeEmbeddings},
		{v1.TextRerankModelTask, v1.RouteTypeRerank},
		{"", v1.RouteTypeChatCompletions},
	}

	for _, tt := range tests {
		ep := &v1.Endpoint{
			Spec: &v1.EndpointSpec{
				Model: &v1.ModelSpec{Task: tt.task},
			},
		}

		assert.Equal(t, tt.expected, getEndpointRouteType(ep))
	}
}

func TestEndpointDirectAddressesAgree(t *testing.T) {
	cases := []struct {
		name      string
		kind      string
		dashboard string
		host      string
		port      int
		wantURL   string
	}{
		{name: "Kubernetes router", kind: v1.KubernetesClusterType, dashboard: "http://router.example:30932", host: "router.example", port: 30932,
			wantURL: "http://router.example:30932/team%2Fa/model%3Fname"},
		{name: "SSH IPv6 serve port", kind: v1.SSHClusterType, dashboard: "http://[2001:db8::1]:8265", host: "2001:db8::1", port: 8000,
			wantURL: "http://[2001:db8::1]:8000/team%2Fa/model%3Fname"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			endpoint := &v1.Endpoint{Metadata: &v1.Metadata{Workspace: "team/a", Name: "model?name"}, Spec: &v1.EndpointSpec{Cluster: "cluster"}, Status: &v1.EndpointStatus{Phase: v1.EndpointPhaseRUNNING}}
			endpoint.Spec.Model = &v1.ModelSpec{Task: v1.TextGenerationModelTask}
			endpoint.Spec.Engine = &v1.EndpointEngineSpec{Engine: "engine", Version: "v2"}
			cluster := v1.Cluster{Spec: &v1.ClusterSpec{Type: tc.kind}, Status: &v1.ClusterStatus{DashboardURL: tc.dashboard}}
			if tc.kind == v1.KubernetesClusterType {
				cluster.Spec.Version = "v1.4.0-alpha.4"
				cluster.Status.ComponentStatus = map[string]*v1.ComponentStatus{v1.ComponentStatusRouterKey: {Version: cluster.Spec.Version}}
			}
			store := &storagemocks.MockStorage{}
			store.On("ListCluster", mock.Anything).Return([]v1.Cluster{cluster}, nil)
			store.On("ListEndpoint", mock.Anything).Return([]v1.Endpoint{*endpoint}, nil)
			store.On("ListEngine", storage.ListOption{Filters: []storage.Filter{
				{Column: "metadata->name", Operator: "eq", Value: strconv.Quote("engine")},
				{Column: "metadata->workspace", Operator: "eq", Value: strconv.Quote("team/a")},
			}}).Return([]v1.Engine{{Spec: &v1.EngineSpec{Versions: []*v1.EngineVersion{
				{Version: "v1"}, {Version: "v2", Capabilities: &v1.EngineCapabilities{SupportedProtocols: map[string][]string{v1.KubernetesClusterType: {v1.ProtocolOpenAIResponses}}}},
			}}}}, nil)
			var pushed kong.Service
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet {
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"message":"Not found"}`))
					return
				}
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "/services", r.URL.Path)
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&pushed))
				w.WriteHeader(http.StatusCreated)
				assert.NoError(t, json.NewEncoder(w).Encode(pushed))
			}))
			defer server.Close()
			client, err := kong.NewClient(&server.URL, server.Client())
			require.NoError(t, err)
			k := &Kong{storage: store, kongClient: client}

			target, err := resolveEndpointTarget(store, endpoint)
			require.NoError(t, err)
			_, err = k.syncEndpointService(endpoint, target.address)
			require.NoError(t, err)
			assert.Equal(t, "http", *pushed.Protocol)
			assert.Equal(t, tc.host, *pushed.Host)
			assert.Equal(t, tc.port, *pushed.Port)
			assert.Equal(t, "/team%2Fa/model%3Fname", *pushed.Path)

			ref, err := resolveEndpointRef(store, "team/a", "model?name")
			require.NoError(t, err)
			want := []string{v1.ProtocolOpenAIChat}
			if tc.kind == v1.KubernetesClusterType {
				want = []string{v1.ProtocolOpenAIResponses}
			}
			require.Equal(t, want, target.protocols)
			require.Equal(t, want, ref.protocols)
			assert.Equal(t, "http", ref.address.Scheme)
			assert.Equal(t, tc.host, ref.address.Host)
			assert.Equal(t, tc.port, ref.address.Port)
			assert.Equal(t, "/team%2Fa/model%3Fname", ref.address.Path)
			serveURL, err := utils.FormatServiceURL(&cluster, endpoint)
			require.NoError(t, err)
			assert.Equal(t, tc.wantURL, serveURL)
			writer := &recordingDeltas{}
			icp := &icpGateway{store: store, writer: writer}
			require.NoError(t, icp.SyncEndpoint(endpoint))
			require.Equal(t, tc.wantURL, writer.events[0].Value.(state.Route).TargetURL)
			endpoint.Status.Phase = v1.EndpointPhasePAUSED
			require.NoError(t, icp.SyncEndpoint(endpoint))
			require.Empty(t, writer.events[1].Value.(state.Route).TargetURL)
			store.AssertExpectations(t)
		})
	}
}
