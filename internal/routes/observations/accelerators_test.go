package observations

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/pkg/cacheobservations"
	"github.com/neutree-ai/neutree/pkg/kvcache"
	"github.com/neutree-ai/neutree/pkg/storage/mocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestSamplesPreserveZeroAndScrapeTime(t *testing.T) {
	now := time.Now()
	body := fmt.Sprintf(`{"status":"success","data":{"resultType":"matrix","result":[
 {"metric":{"__name__":"neutree_accelerator_memory_used_bytes","accelerator_uuid":"gpu","node":"node","instance":"private-target"},"values":[[%d,"40"],[%d,"0"]]},
 {"metric":{"accelerator_uuid":"old"},"values":[[%d,"42"]]},
 {"metric":{"accelerator_uuid":"invalid"},"values":[[%d,"NaN"]]}
 ]}}`, now.Unix()-30, now.Unix()-15, now.Unix()-100, now.Unix())
	samples, err := decodeSamples([]byte(body), now)
	require.NoError(t, err)
	require.Len(t, samples, 1)
	require.Zero(t, samples[0].Value)
	require.Equal(t, float64(now.Unix()-15), samples[0].ObservedAt)
	require.NotContains(t, samples[0].Labels, "instance")
}

func TestRejectPartialOrMalformedResponse(t *testing.T) {
	for _, body := range []string{`{}`, `{"status":"success","isPartial":true,"data":{"resultType":"matrix"}}`, `{"status":"success","data":{"resultType":"vector"}}`} {
		_, err := decodeSamples([]byte(body), time.Now())
		require.Error(t, err)
	}
}

func permission(t *testing.T, s *mocks.MockStorage, allowed bool) {
	s.On("CallDatabaseFunction", "has_permission", mock.Anything, mock.Anything).Run(func(args mock.Arguments) { *args.Get(2).(*bool) = allowed }).Return(nil)
}

func router(deps *Dependencies, authenticated bool) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	middlewares := []gin.HandlerFunc{}
	if authenticated {
		middlewares = append(middlewares, func(c *gin.Context) { c.Set("user_id", "user"); c.Next() })
	}
	RegisterRoutes(r.Group(""), middlewares, deps)
	return r
}

func TestPermissionPrecedesStorageAndMonitoring(t *testing.T) {
	for _, authenticated := range []bool{false, true} {
		t.Run(fmt.Sprint(authenticated), func(t *testing.T) {
			s := mocks.NewMockStorage(t)
			if authenticated {
				permission(t, s, false)
			}
			r := router(&Dependencies{Storage: s, MetricsURL: "http://must-not-call.invalid"}, authenticated)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest("GET", "/clusters/other/private/accelerator-observations", nil))
			expected := http.StatusUnauthorized
			if authenticated {
				expected = http.StatusForbidden
			}
			require.Equal(t, expected, w.Code)
		})
	}
}

func TestEndpointQueriesOnlyItsWorkspaceClusterAndName(t *testing.T) {
	s := mocks.NewMockStorage(t)
	permission(t, s, true)
	s.On("ListEndpoint", resourceFilter("tenant", "model")).Return([]v1.Endpoint{{Spec: &v1.EndpointSpec{Cluster: `cluster"x`}}}, nil)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query().Get("query")
		require.Contains(t, q, `workspace="tenant"`)
		require.Contains(t, q, `neutree_cluster="cluster\"x"`)
		require.Contains(t, q, `endpoint="model"`)
		require.Contains(t, q, "[90s]")
		require.Contains(t, q, runtimeCPUCounter)
		require.Contains(t, q, runtimeMemoryWorkingSet)
		require.NotContains(t, q, "accelerator_uuid")
		require.NotContains(t, q, "neutree_accelerator_memory_used_bytes")
		return emptyMonitoringResponse(), nil
	})}
	w := httptest.NewRecorder()
	router(&Dependencies{Storage: s, MetricsURL: "http://monitoring.invalid", Client: client}, true).
		ServeHTTP(w, httptest.NewRequest("GET", "/endpoints/tenant/model/accelerator-observations?query=malicious", nil))
	require.Equal(t, 200, w.Code, w.Body.String())
	var response Snapshot
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	require.Equal(t, "no_data", response.Status)
}

func TestClusterSnapshotWithMonitoringClockAhead(t *testing.T) {
	now := time.Unix(1700000000, 0)
	scraped := now.Add(-15 * time.Second).Unix()
	s := mocks.NewMockStorage(t)
	permission(t, s, true)
	s.On("ListCluster", resourceFilter("tenant", "cluster")).Return([]v1.Cluster{{}}, nil)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		end := now.Add(89300 * time.Millisecond).Unix()
		if raw := r.URL.Query().Get("time"); raw != "" {
			var err error
			end, err = strconv.ParseInt(raw, 10, 64)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
		result := ""
		if scraped > end-90 && scraped <= end {
			result = fmt.Sprintf(`{"metric":{"accelerator_uuid":"gpu"},"values":[[%d,"0"]]}`, scraped)
		}
		fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[%s]}}`, result)
	}))
	defer upstream.Close()
	r := router(&Dependencies{Storage: s, MetricsURL: upstream.URL, Now: func() time.Time { return now }}, true)
	get := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", "/clusters/tenant/cluster/accelerator-observations", nil))
		return w
	}
	w := get()
	require.Equal(t, http.StatusOK, w.Code)
	var snap Snapshot
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &snap))
	require.Equal(t, "ok", snap.Status)
	require.Len(t, snap.Samples, 1)
	require.Zero(t, snap.Samples[0].Value)
	require.Equal(t, float64(scraped), snap.Samples[0].ObservedAt)

	upstream.Close()
	require.Equal(t, http.StatusServiceUnavailable, get().Code)
}

func emptyMonitoringResponse() *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"status":"success","data":{"resultType":"matrix","result":[]}}`))}
}

func TestClusterReplicaMetrics(t *testing.T) {
	for _, tc := range []struct {
		name         string
		endpointRead bool
	}{
		{name: "cluster read alone excludes workload metrics"},
		{name: "endpoint read adds only accelerator metrics", endpointRead: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := mocks.NewMockStorage(t)
			s.On("CallDatabaseFunction", "has_permission", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
				permission := args.Get(1).(map[string]interface{})["required_permission"]
				*args.Get(2).(*bool) = permission == "cluster:read" || (permission == "endpoint:read" && tc.endpointRead)
			}).Return(nil)
			s.On("ListCluster", resourceFilter("tenant", "cluster")).Return([]v1.Cluster{{}}, nil)
			var query string
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				query = r.URL.Query().Get("query")
				return emptyMonitoringResponse(), nil
			})}
			w := httptest.NewRecorder()
			router(&Dependencies{Storage: s, MetricsURL: "http://monitoring.invalid", Client: client}, true).
				ServeHTTP(w, httptest.NewRequest("GET", "/clusters/tenant/cluster/accelerator-observations", nil))
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			require.Contains(t, query, "neutree_accelerator_memory_used_bytes")
			if tc.endpointRead {
				require.Contains(t, query, "neutree_endpoint_replica_accelerator_memory_used_bytes")
				require.NotContains(t, query, runtimeCPUCounter)
				require.NotContains(t, query, runtimeMemoryWorkingSet)
			} else {
				require.NotContains(t, query, "neutree_endpoint_")
			}
		})
	}
}

func TestEndpointOnlyReaderGetsAssignedHardware(t *testing.T) {
	now := time.Unix(1700000000, 0)
	s := mocks.NewMockStorage(t)
	s.On("CallDatabaseFunction", "has_permission", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		*args.Get(2).(*bool) = args.Get(1).(map[string]interface{})["required_permission"] == "endpoint:read"
	}).Return(nil)
	s.On("ListEndpoint", resourceFilter("tenant", "model")).Return([]v1.Endpoint{{Spec: &v1.EndpointSpec{Cluster: "cluster"}, Status: &v1.EndpointStatus{Resources: &v1.EndpointResourceStatus{Replicas: []v1.ReplicaDeviceAllocation{
		{InstanceID: "pod-a", NodeID: "node-a", Devices: []v1.DeviceAllocation{{UUID: "gpu.1"}}},
		{InstanceID: "pod-b", NodeID: "node-a", Devices: []v1.DeviceAllocation{{UUID: "gpu.1"}}},
		{InstanceID: "pod-c", NodeID: "node-b", Devices: []v1.DeviceAllocation{{UUID: "gpu-2"}}},
	}}}}}, nil)
	var scopes []string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query().Get("query")
		require.Contains(t, q, `workspace="tenant"`)
		require.Contains(t, q, `neutree_cluster="cluster"`)
		require.Contains(t, q, "[90s]")
		require.NotContains(t, q, "[90s:]")
		if strings.Contains(q, `endpoint="model"`) {
			scopes = append(scopes, "model")
			require.Contains(t, q, runtimeCPUCounter)
			require.Contains(t, q, runtimeMemoryWorkingSet)
			return emptyMonitoringResponse(), nil
		}

		require.NotContains(t, q, `endpoint=`)
		require.NotContains(t, q, "neutree_accelerator_memory_used_bytes")
		require.NotContains(t, q, "neutree_accelerator_utilization_ratio")
		require.Contains(t, q, "neutree_node_accelerator_example_info")
		require.Contains(t, q, "neutree_node_accelerator_other_info")
		if strings.Contains(q, `node="node-b"`) {
			scopes = append(scopes, "node-b")
			require.Contains(t, q, `accelerator_uuid=~"gpu-2"`)
			require.NotContains(t, q, "gpu.1")
			return emptyMonitoringResponse(), nil
		}

		scopes = append(scopes, "node-a")
		require.Contains(t, q, `node="node-a"`)
		require.Contains(t, q, `accelerator_uuid=~"gpu\\.1"`)
		require.NotContains(t, q, "gpu-2")
		body := fmt.Sprintf(`{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"__name__":"neutree_node_accelerator_example_info","node":"node-a","accelerator_uuid":"gpu.1","driver_version":"24.1","example_capable":"1","private":"hidden"},"values":[[%d,"1"]]}]}}`, now.Unix()-20)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	w := httptest.NewRecorder()
	router(&Dependencies{
		Storage: s, MetricsURL: "http://monitoring.invalid", Client: client, Now: func() time.Time { return now },
		ExtraAcceleratorMetrics: []string{"neutree_node_accelerator_example_info", "neutree_node_accelerator_other_info"},
		ExtraAcceleratorLabels:  []string{"example_capable"},
	}, true).ServeHTTP(w, httptest.NewRequest("GET", "/endpoints/tenant/model/accelerator-observations", nil))
	require.Equal(t, 200, w.Code, w.Body.String())
	require.ElementsMatch(t, []string{"model", "node-a", "node-b"}, scopes)
	require.Contains(t, w.Body.String(), `"example_capable":"1"`)
	require.NotContains(t, w.Body.String(), "hidden")
}

func TestEndpointCacheUsesOneScopedL1Query(t *testing.T) {
	s := mocks.NewMockStorage(t)
	permission(t, s, true)
	s.On("ListEndpoint", resourceFilter("tenant", "model")).Return([]v1.Endpoint{{
		Spec: &v1.EndpointSpec{Cluster: "cluster", KVCache: &v1.EndpointKVCacheSpec{Provider: "example"}},
		Status: &v1.EndpointStatus{Resources: &v1.EndpointResourceStatus{Replicas: []v1.ReplicaDeviceAllocation{
			{NodeID: "node.a", Devices: []v1.DeviceAllocation{{UUID: "gpu-1"}, {UUID: "gpu-2"}}},
			{NodeID: "node-b", Devices: []v1.DeviceAllocation{{UUID: "gpu-3"}}},
		}}},
	}}, nil)
	now := time.Unix(1700000000, 0)
	clockReads := 0
	var queries []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("time"); got != strconv.FormatInt(now.Unix(), 10) {
			t.Errorf("query time = %q, want %d", got, now.Unix())
		}
		queries = append(queries, r.URL.Query().Get("query"))
		fmt.Fprint(w, `{"status":"success","data":{"resultType":"matrix","result":[]}}`)
	}))
	defer upstream.Close()

	w := httptest.NewRecorder()
	router(&Dependencies{Storage: s, MetricsURL: upstream.URL, Now: func() time.Time {
		clockReads++
		return now
	}, KVCacheProviders: kvcache.Providers{"example": resourceObserver{}}}, true).ServeHTTP(w,
		httptest.NewRequest("GET", "/endpoints/tenant/model/accelerator-observations", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	// One replica query, two physical-device queries, and one shared L1 query.
	require.Equal(t, 1, clockReads)
	require.Len(t, queries, 4)
	l1Queries := 0
	for _, query := range queries {
		require.NotContains(t, query, "vllm:kv_cache_usage_perc")
		require.NotContains(t, query, "vllm:gpu_cache_usage_perc")
		if strings.Contains(query, "example_cache") {
			l1Queries++
			require.Contains(t, query, `node=~"node-b|node\\.a"`)
			require.Contains(t, query, `workspace="tenant"`)
			require.Contains(t, query, `neutree_cluster="cluster"`)
			require.Contains(t, query, `example_cache`)
			require.NotContains(t, query, "accelerator_uuid")
		}
	}
	require.Equal(t, 1, l1Queries)
	var snap Snapshot
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &snap))
	require.Equal(t, []Sample{{Metric: "example_cache", Value: 0, ObservedAt: float64(now.Unix())}}, snap.Samples)
}

func TestHardwareLabelsRequireExplicitExtension(t *testing.T) {
	now := time.Now()
	body := fmt.Sprintf(`{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"__name__":"neutree_node_accelerator_example_info","node":"node","accelerator_uuid":"gpu","example_capable":"1","private":"hidden"},"values":[[%d,"1"]]}]}}`, now.Unix())
	samples, err := decodeSamples([]byte(body), now)
	require.NoError(t, err)
	require.NotContains(t, samples[0].Labels, "example_capable")
	samples, err = decodeSamples([]byte(body), now, "example_capable")
	require.NoError(t, err)
	require.Equal(t, "1", samples[0].Labels["example_capable"])
	require.NotContains(t, samples[0].Labels, "private")
}

type resourceObserver struct{ kvcache.VLLMNative }

func (resourceObserver) ResourceQueries(scope cacheobservations.Scope) []cacheobservations.Query {
	nodes := []string{}
	for _, node := range scope.Nodes {
		nodes = append(nodes, regexp.QuoteMeta(node))
	}
	return []cacheobservations.Query{{Expression: fmt.Sprintf(`example_cache{workspace=%s,neutree_cluster=%s,node=~%s}`, strconv.Quote(scope.Workspace), strconv.Quote(scope.Cluster), strconv.Quote(strings.Join(nodes, "|"))), Decode: func(_ []byte, now time.Time) ([]cacheobservations.Sample, error) {
		return []cacheobservations.Sample{{Metric: "example_cache", Value: 0, ObservedAt: float64(now.Unix())}}, nil
	}}}
}

func TestCPUUsageCores(t *testing.T) {
	now := time.Unix(1000, 0)
	for _, tc := range []struct {
		name     string
		history  string
		latest   float64
		wantRate float64
		hasRate  bool
	}{
		{name: "last scrape interval", history: `[[940,"0"],[970,"10"]]`, latest: 13, wantRate: 0.2, hasRate: true},
		{name: "skip an unusable counter point", history: `[[940,"0"],[970,"NaN"]]`, latest: 9, wantRate: 0.2, hasRate: true},
		{name: "counter reset", history: `[[970,"10"]]`, latest: 3, wantRate: 0.2, hasRate: true},
		{name: "zero CPU rate remains known", history: `[[970,"3"]]`, latest: 3, hasRate: true},
		{name: "first scrape has no rate", history: `[]`, latest: 3},
		{name: "no earlier valid sample", history: `[[970,"NaN"]]`, latest: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var history [][2]json.RawMessage
			require.NoError(t, json.Unmarshal([]byte(tc.history), &history))
			rate, ok := cpuUsageCores(Sample{ObservedAt: 985, Value: tc.latest}, history, now)
			require.Equal(t, tc.hasRate, ok)
			if ok {
				require.InDelta(t, tc.wantRate, rate, 1e-12)
			}
		})
	}
}

func TestRuntimeSamplesWithoutAcceleratorUUID(t *testing.T) {
	now := time.Unix(1700000000, 0)
	latestAt := now.Unix() - 15
	body := fmt.Sprintf(`{"status":"success","data":{"resultType":"matrix","result":[
		{"metric":{"__name__":"%[1]s","node":"worker","replica":"replica-a","instance_id":"actor-a","container":"Backend","container_id":"container-a","workload_role":"backend","private":"hidden"},
		 "values":[[%[2]d,"10"],[%[3]d,"13"]]},
		{"metric":{"__name__":"%[1]s","node":"worker","replica":"replica-b","instance_id":"actor-b","container":"Backend","container_id":"container-b","workload_role":"backend"},
		 "values":[[%[3]d,"1"]]}
	]}}`, runtimeCPUCounter, latestAt-15, latestAt)
	samples, err := decodeSamples([]byte(body), now)
	require.NoError(t, err)
	require.Len(t, samples, 3)
	require.Equal(t, runtimeCPUCounter, samples[0].Metric)
	require.Equal(t, 13.0, samples[0].Value)
	require.Subset(t, samples[0].Labels, map[string]string{
		"node": "worker", "replica": "replica-a", "instance_id": "actor-a",
		"container": "Backend", "container_id": "container-a", "workload_role": "backend",
	})
	require.NotContains(t, samples[0].Labels, "private")
	require.Equal(t, Sample{Metric: runtimeCPUCores, Labels: samples[0].Labels, Value: 0.2, ObservedAt: float64(latestAt)}, samples[1])
	require.Equal(t, runtimeCPUCounter, samples[2].Metric)
	require.Equal(t, "container-b", samples[2].Labels["container_id"])

	body = fmt.Sprintf(`{"status":"success","data":{"resultType":"matrix","result":[
		{"metric":{"__name__":"%[1]s","node":"worker","replica":"replica-a","instance_id":"actor-a","container":"Backend","workload_role":"backend"},"values":[[%[2]d,"0"]]},
		{"metric":{"__name__":"%[1]s","node":"worker","replica":"replica-b","container":"Backend","workload_role":"backend"},"values":[[%[2]d,"42"]]},
		{"metric":{"__name__":"%[1]s","node":"worker","replica":"replica-c","instance_id":"actor-c","container":"Backend","workload_role":"backend"},"values":[[%[3]d,"42"]]},
		{"metric":{"__name__":"%[1]s","node":"worker","replica":"replica-d","instance_id":"actor-d","container":"Backend","workload_role":"backend"},"values":[[%[4]d,"42"]]}
	]}}`, runtimeMemoryWorkingSet, latestAt, now.Unix()-91, now.Unix()+6)
	samples, err = decodeSamples([]byte(body), now)
	require.NoError(t, err)
	require.Len(t, samples, 1)
	require.Equal(t, runtimeMemoryWorkingSet, samples[0].Metric)
	require.Equal(t, "actor-a", samples[0].Labels["instance_id"])
	require.Equal(t, float64(now.Unix()-15), samples[0].ObservedAt)
	require.Zero(t, samples[0].Value)
}
