package observations

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/pkg/cacheobservations"
	"github.com/neutree-ai/neutree/pkg/kvcache"
	"github.com/neutree-ai/neutree/pkg/storage/mocks"
	"github.com/stretchr/testify/require"
)

func TestPerformanceRange(t *testing.T) {
	for _, tc := range []struct {
		query      string
		span, step int64
		invalid    bool
	}{
		{"", 300, 15, false}, {"window=1h", 3600, 15, false}, {"window=24h", 86400, 240, false},
		{"start=100&end=2592100", 2592000, 7200, false},
		{query: "window=invalid", invalid: true}, {query: "start=100", invalid: true},
		{query: "start=200&end=100", invalid: true}, {query: "start=0&end=2592001", invalid: true},
	} {
		t.Run(tc.query, func(t *testing.T) {
			q, err := url.ParseQuery(tc.query)
			require.NoError(t, err)
			got, err := performanceRange(q, time.Unix(3000000, 0))
			if tc.invalid {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.span, got.End-got.Start)
			require.Equal(t, tc.step, got.Step)
		})
	}
}

func TestPerformanceTrendsRoute(t *testing.T) {
	s := mocks.NewMockStorage(t)
	permission(t, s, true)
	s.On("ListEndpoint", resourceFilter("tenant", "chat")).Return([]v1.Endpoint{{Spec: &v1.EndpointSpec{Cluster: "cluster-a", KVCache: &v1.EndpointKVCacheSpec{Provider: "example"}}, Status: &v1.EndpointStatus{Resources: &v1.EndpointResourceStatus{Replicas: []v1.ReplicaDeviceAllocation{{NodeID: "worker.1"}}}}}}, nil)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query()
		require.Contains(t, q.Get("query"), `workspace="tenant",neutree_cluster="cluster-a",application="chat"`)
		require.Contains(t, q.Get("query"), "example_cache_performance")
		require.NotContains(t, q.Get("query"), "cum_")
		require.NotContains(t, q.Get("query"), "prefix_cache_hits_total")
		if r.URL.Path == "/api/v1/query" {
			require.Equal(t, "400", q.Get("time"))
			require.Equal(t, "1", q.Get("nocache"))
			require.Contains(t, q.Get("query"), "[300s]")
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"status":"success","data":{"resultType":"vector","result":[
   {"metric":{"metric":"ttft_avg_seconds"},"value":[400,"0.15"]},
   {"metric":{"metric":"prompt_tokens_per_second"},"value":[400,"4"]},
   {"metric":{"metric":"generation_tokens_per_second"},"value":[400,"2"]},
   {"metric":{"metric":"tpot_avg_seconds"},"value":[400,"NaN"]},
   {"metric":{"metric":"l1_hit_rate"},"value":[400,"1.01"]}
  ]}}`))}, nil
		}
		require.Equal(t, "/api/v1/query_range", r.URL.Path)
		require.Equal(t, "400", q.Get("end"))
		require.Equal(t, "15", q.Get("step"))
		require.Equal(t, "100", q.Get("start"))
		require.Contains(t, q.Get("query"), "[60s]")
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"status":"success","data":{"resultType":"matrix","result":[
   {"metric":{"metric":"prompt_tokens_per_second"},"values":[[100,"10"],[115,"0"]]},
   {"metric":{"metric":"generation_tokens_per_second"},"values":[[100,"2"],[115,"0"]]},
   {"metric":{"metric":"ttft_avg_seconds"},"values":[[100,"0.2"],[115,"NaN"]]},
   {"metric":{"metric":"cum_ttft_avg_seconds"},"values":[[115,"0.2"]]},
   {"metric":{"metric":"l1_hit_rate"},"values":[[100,"0.8"]]}
  ]}}`))}, nil
	})}
	w := httptest.NewRecorder()
	router(&Dependencies{Storage: s, MetricsURL: "http://metrics", Client: client, KVCacheProviders: kvcache.Providers{"example": performanceObserver{t: t}}}, true).ServeHTTP(w, httptest.NewRequest("GET", "/endpoints/tenant/chat/performance-trends?start=100&end=400", nil))
	require.Equal(t, 200, w.Code, w.Body.String())
	var got performanceTrends
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	require.Equal(t, "ok", got.Status)
	require.Equal(t, "custom", got.Window)
	require.Equal(t, map[string]float64{"ttft_avg_seconds": 0.15, "l1_hit_rate": 1,
		"prompt_tokens_per_second": 4, "generation_tokens_per_second": 2, "total_tokens_per_second": 6}, got.Summary)
	byMetric := map[string]performanceSeries{}
	for _, series := range got.Series {
		byMetric[series.Metric] = series
	}
	require.Equal(t, []performancePoint{{Timestamp: 100, Value: 12}, {Timestamp: 115, Value: 0}}, byMetric["total_tokens_per_second"].Points)
	require.Equal(t, []performancePoint{{Timestamp: 100, Value: 0.2}}, byMetric["ttft_avg_seconds"].Points)
	require.Equal(t, "ratio", byMetric["l1_hit_rate"].Unit)
	require.NotContains(t, byMetric, "cum_ttft_avg_seconds")
}

func TestPerformanceQueryWithoutCacheObserverKeepsPrefixFallback(t *testing.T) {
	query := performanceQueries(&Dependencies{}, "tenant", "chat", "60s", v1.Endpoint{Spec: &v1.EndpointSpec{Cluster: "cluster-a"}})
	require.Contains(t, query, "vllm:prompt_tokens_by_source_total")
	require.Contains(t, query, "vllm:prefix_cache_hits_total")
}

func TestPerformanceTrendsMonitoringStates(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		invalid    bool
	}{
		{"empty", `{"status":"success","data":{"resultType":"matrix","result":[]}}`, false},
		{"partial", `{"status":"success","isPartial":true,"data":{"resultType":"matrix","result":[]}}`, true},
		{"error", `{"status":"error"}`, true},
		{"wrong type", `{"status":"success","data":{"resultType":"vector"}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			series, err := decodePerformanceTrends([]byte(tc.body), performanceTrends{Start: 100, End: 400}, monitoringMatrix)
			if tc.invalid {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, series)
			require.Empty(t, series)
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type performanceObserver struct {
	kvcache.VLLMNative
	t *testing.T
}

func (p performanceObserver) PerformanceQueries(scope cacheobservations.Scope) []string {
	require.Contains(p.t, []string{"60s", "300s"}, scope.Window)
	scope.Window = ""
	require.Equal(p.t, cacheobservations.Scope{Workspace: "tenant", Cluster: "cluster-a", Endpoint: "chat", Nodes: []string{"worker.1"}}, scope)
	return []string{"example_cache_performance"}
}

func TestPerformanceTrendsRequiresEndpointRead(t *testing.T) {
	s := mocks.NewMockStorage(t)
	permission(t, s, false)
	w := httptest.NewRecorder()
	router(&Dependencies{Storage: s, MetricsURL: "http://must-not-call.invalid"}, true).ServeHTTP(w, httptest.NewRequest("GET", "/endpoints/tenant/chat/performance-trends", nil))
	require.Equal(t, http.StatusForbidden, w.Code)
}
