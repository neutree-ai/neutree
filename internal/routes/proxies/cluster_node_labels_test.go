package proxies

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

func TestNodeLabelsCanonicalBeforeSigning(t *testing.T) {
	current := v1.Cluster{
		Metadata: &v1.Metadata{UpdateTimestamp: "current"},
		Spec: &v1.ClusterSpec{Type: v1.KubernetesClusterType, Nodes: []v1.ClusterNodeSpec{
			{Name: "worker", UID: "one", Labels: map[string]string{"neutree.ai/team": "a"}},
		}},
	}
	for _, test := range []struct {
		name, spec, expected string
		conditional          bool
	}{
		{"clear final label", `{"type":"kubernetes","nodes":[{"name":"worker","labels":{}}]}`, `[]`, true},
		{"preserve on legacy update", `{"type":"kubernetes"}`, `[{"name":"worker","uid":"one","labels":{"neutree.ai/team":"a"}}]`, false},
		{"reject clearing without a timestamp", `{"type":"kubernetes","nodes":[{"name":"worker","labels":{}}]}`, "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			query := url.Values{"id": {"eq.1"}}
			if test.conditional {
				query.Set("metadata->>update_timestamp", "eq.current")
			}
			store := clusterLookupServer(t, query, []v1.Cluster{current}, nil)
			router := gin.New()
			router.PATCH("/clusters", withCallerToken, PrepareClusterNodeLabels(store), func(ctx *gin.Context) {
				var body struct {
					Spec map[string]json.RawMessage `json:"spec"`
				}
				require.NoError(t, json.NewDecoder(ctx.Request.Body).Decode(&body))
				require.Equal(t, "eq.current", ctx.Request.URL.Query().Get("metadata->>update_timestamp"))
				require.JSONEq(t, test.expected, string(body.Spec["nodes"]))
				ctx.Status(http.StatusNoContent)
			})
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPatch, "/clusters?"+query.Encode(), strings.NewReader(`{"spec":`+test.spec+`}`)))
			if test.expected == "" {
				require.Equal(t, http.StatusBadRequest, recorder.Code)
				require.Contains(t, recorder.Body.String(), "update_timestamp")
				return
			}
			require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
		})
	}
}

func TestMergeNodeSchedulingAndLabels(t *testing.T) {
	old := v1.ClusterNodeSpec{Name: "gpu", Disable: true, CordonDevices: []string{"GPU-a"}, UID: "one", Labels: map[string]string{"neutree.ai/team": "blue"}}
	current := &v1.Cluster{Spec: &v1.ClusterSpec{Nodes: []v1.ClusterNodeSpec{old}}}
	for _, test := range []struct {
		name    string
		request []v1.ClusterNodeSpec
		want    v1.ClusterNodeSpec
	}{
		{"omitted list", nil, v1.ClusterNodeSpec{Name: old.Name, UID: old.UID, Labels: old.Labels}},
		{"restore all preserves labels", []v1.ClusterNodeSpec{}, v1.ClusterNodeSpec{Name: old.Name, UID: old.UID, Labels: old.Labels}},
		{"legacy GPU edit", []v1.ClusterNodeSpec{{Name: old.Name, Disable: true}}, v1.ClusterNodeSpec{Name: old.Name, Disable: true, UID: old.UID, Labels: old.Labels}},
		{"clear labels preserves scheduling", []v1.ClusterNodeSpec{{Name: old.Name, Disable: true, CordonDevices: old.CordonDevices, Labels: map[string]string{}}}, v1.ClusterNodeSpec{Name: old.Name, Disable: true, CordonDevices: old.CordonDevices}},
	} {
		t.Run(test.name, func(t *testing.T) {
			next, _, err := mergeNodeLabels(current, test.request)
			require.NoError(t, err)
			require.Equal(t, []v1.ClusterNodeSpec{test.want}, next)
		})
	}
	_, _, err := mergeNodeLabels(current, []v1.ClusterNodeSpec{{Name: old.Name, Labels: map[string]string{}}})
	require.ErrorContains(t, err, "preserve scheduling")
}

func TestMergeNodeLabels(t *testing.T) {
	const team = "neutree.ai/team"
	old := v1.ClusterNodeSpec{Name: "worker", UID: "original", Labels: map[string]string{team: "a"}}
	current := &v1.Cluster{
		Spec: &v1.ClusterSpec{Nodes: []v1.ClusterNodeSpec{old}},
		Status: &v1.ClusterStatus{ResourceInfo: &v1.ClusterResources{NodeResources: map[string]*v1.NodeResourceStatus{
			"worker": {UID: old.UID, Labels: map[string]string{team: "a", "neutree.ai/external": "other"}},
			"cpu":    {UID: "new"},
		}}},
	}
	for _, requested := range [][]v1.ClusterNodeSpec{nil, {}, {{Name: old.Name}}} {
		next, changed, err := mergeNodeLabels(current, requested)
		require.NoError(t, err)
		require.False(t, changed)
		require.Equal(t, []v1.ClusterNodeSpec{old}, next)
	}

	added := v1.ClusterNodeSpec{Name: "cpu", Labels: map[string]string{team: ""}}
	next, changed, err := mergeNodeLabels(current, []v1.ClusterNodeSpec{added})
	require.NoError(t, err)
	require.True(t, changed)
	added.UID = "new"
	require.Equal(t, []v1.ClusterNodeSpec{added, old}, next)
	for _, key := range []string{"pool", "neutree.ai.evil/team", "neutree.ai/nvidia-vgpu-enabled", "neutree.ai/external"} {
		_, _, err = mergeNodeLabels(current, []v1.ClusterNodeSpec{{Name: "worker", Labels: map[string]string{key: "other"}}})
		require.Error(t, err)
	}

	current.Status.ResourceInfo.NodeResources["worker"].UID = "replacement"
	_, _, err = mergeNodeLabels(current, []v1.ClusterNodeSpec{{Name: "worker", Labels: map[string]string{team: "b"}}})
	require.Error(t, err)
	next, changed, err = mergeNodeLabels(current, []v1.ClusterNodeSpec{{Name: "worker", Labels: map[string]string{}}})
	require.NoError(t, err)
	require.True(t, changed)
	require.Empty(t, next)
}
