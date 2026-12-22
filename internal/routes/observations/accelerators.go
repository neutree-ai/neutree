// Package observations serves bounded, resource-scoped monitoring snapshots.
// Measurements deliberately stay out of the resource reconciliation/write path.
package observations

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/middleware"
	"github.com/neutree-ai/neutree/pkg/cacheobservations"
	"github.com/neutree-ai/neutree/pkg/clustercache"
	"github.com/neutree-ai/neutree/pkg/kvcache"
	"github.com/neutree-ai/neutree/pkg/storage"
)

const maxResponseBytes = 8 << 20

const monitoringSuccess = "success"

const endpointReadPermission = "endpoint:read"

const runtimeCPUCounter = "neutree_endpoint_replica_cpu_usage_seconds_total"
const runtimeCPUCores = "neutree_endpoint_replica_cpu_usage_cores"
const runtimeMemoryWorkingSet = "neutree_endpoint_replica_memory_working_set_bytes"

var physicalMetrics = []string{
	"neutree_accelerator_memory_used_bytes", "neutree_accelerator_memory_total_bytes",
	"neutree_accelerator_utilization_ratio", "neutree_accelerator_temperature_celsius",
	"neutree_accelerator_power_usage_watts", "neutree_node_accelerator_hardware_info",
	"neutree_node_accelerator_nvidia_info",
}

var replicaAcceleratorMetrics = []string{
	"neutree_endpoint_replica_accelerator_memory_used_bytes",
	"neutree_endpoint_replica_accelerator_utilization_ratio",
}

type Dependencies struct {
	ClusterCacheProviders   *clustercache.Providers
	KVCacheProviders        kvcache.Providers
	Storage                 storage.Storage
	MetricsURL              string
	Client                  *http.Client
	Now                     func() time.Time
	ExtraAcceleratorMetrics []string
	ExtraAcceleratorLabels  []string
}

type Sample = cacheobservations.Sample

type Snapshot struct {
	Status  string   `json:"status"`
	Samples []Sample `json:"samples"`
}

func RegisterRoutes(group *gin.RouterGroup, middlewares []gin.HandlerFunc, deps *Dependencies) {
	if deps.Client == nil {
		deps.Client = &http.Client{Timeout: 5 * time.Second}
	}

	if deps.Now == nil {
		deps.Now = time.Now
	}

	for _, resource := range []string{"clusters", "endpoints"} {
		route := group.Group("/" + resource + "/:workspace/:name")
		route.Use(middlewares...)

		permission := "cluster:read"

		if resource == "endpoints" {
			permission = endpointReadPermission

			route.GET("/performance-trends", middleware.RequireWorkspacePermission(permission,
				middleware.PermissionDependencies{Storage: deps.Storage}), performanceTrendsHandler(deps))
		}

		if resource == "clusters" {
			route.GET("/accelerator-utilization-trend", middleware.RequireWorkspacePermission(permission,
				middleware.PermissionDependencies{Storage: deps.Storage}), trendHandler(deps))
		}

		route.GET("/accelerator-observations", middleware.RequireWorkspacePermission(permission,
			middleware.PermissionDependencies{Storage: deps.Storage}), handler(deps, resource))
	}
}

func resourceFilter(workspace, name string) storage.ListOption {
	return storage.ListOption{Filters: []storage.Filter{
		{Column: "metadata->workspace", Operator: "eq", Value: strconv.Quote(workspace)},
		{Column: "metadata->name", Operator: "eq", Value: strconv.Quote(name)},
	}}
}

func handler(deps *Dependencies, resource string) gin.HandlerFunc {
	return func(c *gin.Context) {
		workspace, name := c.Param("workspace"), c.Param("name")
		cluster, endpoint := name, ""

		metrics := append(append([]string{}, physicalMetrics...), deps.ExtraAcceleratorMetrics...)
		var devices [][2]string
		var cacheProvider any

		if resource == "endpoints" {
			items, err := deps.Storage.ListEndpoint(resourceFilter(workspace, name))

			if err != nil {
				c.JSON(500, gin.H{"error": "failed to read endpoint"})
				return
			}

			if len(items) != 1 || items[0].Spec == nil {
				c.JSON(404, gin.H{"error": "endpoint not found"})
				return
			}

			cluster, endpoint = items[0].Spec.Cluster, name

			if cache := items[0].Spec.KVCache; cache != nil {
				cacheProvider, _ = deps.KVCacheProviders.Get(cache.Provider)
			}

			metrics = append([]string{runtimeCPUCounter, runtimeMemoryWorkingSet}, replicaAcceleratorMetrics...)

			devices = endpointDevices(items[0].Status)
		} else {
			items, err := deps.Storage.ListCluster(resourceFilter(workspace, name))

			if err != nil {
				c.JSON(500, gin.H{"error": "failed to read cluster"})
				return
			}

			if len(items) != 1 {
				c.JSON(404, gin.H{"error": "cluster not found"})
				return
			}

			providerName := ""
			if items[0].Spec != nil && items[0].Spec.Cache != nil {
				providerName = items[0].Spec.Cache.Provider
			}

			if providerName == "" && items[0].Status != nil && items[0].Status.Cache != nil {
				providerName = items[0].Status.Cache.Provider
			}

			cacheProvider, _ = deps.ClusterCacheProviders.Get(providerName)

			// Cluster visibility alone must not reveal workload measurements.
			allowed, err := middleware.CheckWorkspacePermission(deps.Storage, c.GetString("user_id"), workspace, endpointReadPermission)

			if err != nil {
				c.JSON(500, gin.H{"error": "failed to check permissions"})
				return
			}

			if allowed {
				metrics = append(metrics, replicaAcceleratorMetrics...)
			}
		}

		c.Header("Cache-Control", "no-store")

		if deps.MetricsURL == "" {
			c.JSON(200, Snapshot{Status: "not_configured", Samples: []Sample{}})
			return
		}

		selector := fmt.Sprintf("{__name__=~%s,workspace=%s,neutree_cluster=%s",
			strconv.Quote(strings.Join(metrics, "|")), strconv.Quote(workspace), strconv.Quote(cluster))

		if endpoint != "" {
			selector += ",endpoint=" + strconv.Quote(endpoint)
		}

		// A range vector preserves original scrape timestamps. An instant vector
		// reports evaluation time and can make old measurements look fresh.
		queries := []string{selector + "}[90s]"}

		if len(devices) > 0 {
			physical := []string{
				"neutree_accelerator_memory_total_bytes", "neutree_accelerator_temperature_celsius",
				"neutree_accelerator_power_usage_watts", "neutree_node_accelerator_hardware_info", "neutree_node_accelerator_nvidia_info",
			}
			physical = append(physical, deps.ExtraAcceleratorMetrics...)

			byNode := map[string][]string{}
			for _, device := range devices {
				byNode[device[0]] = append(byNode[device[0]], regexp.QuoteMeta(device[1]))
			}

			for node, uuids := range byNode {
				queries = append(queries, fmt.Sprintf("{__name__=~%s,workspace=%s,neutree_cluster=%s,node=%s,accelerator_uuid=~%s}[90s]",
					strconv.Quote(strings.Join(physical, "|")), strconv.Quote(workspace), strconv.Quote(cluster),
					strconv.Quote(node), strconv.Quote(strings.Join(uuids, "|"))))
			}
		}

		ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
		defer cancel()

		// Use one evaluation time for the monitoring window and every freshness check.
		now := deps.Now().Truncate(time.Second)
		samples := []Sample{}

		for _, query := range queries {
			batch, err := querySamples(ctx, deps, query, now)
			if err != nil {
				c.JSON(503, gin.H{"error": "monitoring unavailable"})
				return
			}

			samples = append(samples, batch...)
		}

		if provider, ok := cacheProvider.(cacheobservations.ResourceProvider); ok {
			nodes := []string{}

			seen := map[string]bool{}
			for _, device := range devices {
				if !seen[device[0]] {
					nodes = append(nodes, device[0])
					seen[device[0]] = true
				}
			}

			sort.Strings(nodes)

			for _, query := range provider.ResourceQueries(cacheobservations.Scope{Workspace: workspace, Cluster: cluster, Endpoint: endpoint, Nodes: nodes}) {
				batch, err := querySamples(ctx, deps, query.Expression, now, query.Decode)
				if err != nil {
					c.JSON(503, gin.H{"error": "monitoring unavailable"})
					return
				}

				samples = append(samples, batch...)
			}
		}

		status := "ok"

		if len(samples) == 0 {
			status = monitoringNoData
		}

		c.JSON(200, Snapshot{Status: status, Samples: samples})
	}
}

func querySamples(ctx context.Context, deps *Dependencies, query string, now time.Time, decode ...func([]byte, time.Time) ([]Sample, error)) ([]Sample, error) {
	u, err := url.Parse(strings.TrimRight(deps.MetricsURL, "/") + "/api/v1/query")
	if err != nil {
		return nil, err
	}

	params := u.Query()
	params.Set("query", query)
	params.Set("time", strconv.FormatInt(now.Unix(), 10))
	u.RawQuery = params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}

	resp, err := deps.Client.Do(req)
	if err != nil {
		return nil, err
	}

	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != 200 || len(body) > maxResponseBytes {
		return nil, fmt.Errorf("invalid monitoring response")
	}

	if len(decode) > 0 && decode[0] != nil {
		return decode[0](body, now)
	}

	return decodeSamples(body, now, deps.ExtraAcceleratorLabels...)
}

func decodeSamples(body []byte, now time.Time, extraLabels ...string) ([]Sample, error) {
	var response struct {
		Status    string `json:"status"`
		IsPartial bool   `json:"isPartial"`
		Data      struct {
			ResultType string `json:"resultType"`
			Result     []struct {
				Metric map[string]string    `json:"metric"`
				Values [][2]json.RawMessage `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}

	if err := json.Unmarshal(body, &response); err != nil {
		return nil, err
	}

	if response.Status != monitoringSuccess || response.IsPartial || response.Data.ResultType != monitoringMatrix {
		return nil, fmt.Errorf("invalid monitoring response")
	}

	labelKeys := append(strings.Fields("node accelerator_uuid accelerator_index accelerator_type product endpoint replica instance_id vdevice_index "+
		"memory_total_bytes architecture cuda_capability driver_version cuda_driver_version pcie_bus_id pcie_generation pcie_width numa_node nvlink nvswitch"),
		extraLabels...)
	hostKeys := strings.Fields("node endpoint replica instance_id container container_id workload_role")
	result := []Sample{}

	for _, series := range response.Data.Result {
		if len(series.Values) == 0 {
			continue
		}

		name := series.Metric["__name__"]

		keys := labelKeys

		if name == runtimeCPUCounter || name == runtimeMemoryWorkingSet {
			if series.Metric["workload_role"] != "backend" || series.Metric["node"] == "" ||
				series.Metric["replica"] == "" || series.Metric["container"] == "" ||
				(series.Metric["container_id"] == "" && series.Metric["instance_id"] == "") {
				continue
			}

			keys = hostKeys
		} else if series.Metric["accelerator_uuid"] == "" {
			continue
		}

		last := len(series.Values) - 1

		timestamp, value, valid := observationPoint(series.Values[last], now)
		if !valid {
			continue
		}

		labels := map[string]string{}

		for _, key := range keys {
			if value, ok := series.Metric[key]; ok {
				labels[key] = value
			}
		}

		if labels["endpoint"] == "" && series.Metric["application"] != "" {
			labels["endpoint"] = series.Metric["application"]
		}

		// Keep the counter even on the first scrape so a replacement supersedes an old rate.
		latest := Sample{Metric: name, Labels: labels, Value: value, ObservedAt: timestamp}
		result = append(result, latest)

		if name == runtimeCPUCounter {
			if cores, ok := cpuUsageCores(latest, series.Values[:last], now); ok {
				result = append(result, Sample{Metric: runtimeCPUCores, Labels: labels, Value: cores, ObservedAt: timestamp})
			}
		}
	}

	return result, nil
}

func cpuUsageCores(latest Sample, history [][2]json.RawMessage, now time.Time) (float64, bool) {
	for i := len(history) - 1; i >= 0; i-- {
		previousAt, previous, ok := observationPoint(history[i], now)
		if !ok || previousAt >= latest.ObservedAt {
			continue
		}

		if previous > latest.Value {
			// After a counter reset only work since the reset is known.
			previous = 0
		}

		return (latest.Value - previous) / (latest.ObservedAt - previousAt), true
	}

	return 0, false
}

// observationPoint keeps original scrape time and rejects unusable measurements.
func observationPoint(point [2]json.RawMessage, now time.Time) (float64, float64, bool) {
	var timestamp float64

	var raw string
	if json.Unmarshal(point[0], &timestamp) != nil || json.Unmarshal(point[1], &raw) != nil {
		return 0, 0, false
	}

	value, err := strconv.ParseFloat(raw, 64)
	valid := err == nil && !math.IsNaN(value) && !math.IsInf(value, 0) && value >= 0 &&
		timestamp >= float64(now.Unix()-90) && timestamp <= float64(now.Unix()+5)

	return timestamp, value, valid
}

func endpointDevices(status *v1.EndpointStatus) [][2]string {
	var devices [][2]string

	if status != nil && status.Resources != nil && status.Phase != "Paused" && status.Phase != "Deleted" {
		seen := map[[2]string]bool{}

		for _, replica := range status.Resources.Replicas {
			for _, device := range replica.Devices {
				node := device.NodeID
				if node == "" {
					node = replica.NodeID
				}

				key := [2]string{node, device.UUID}
				if node != "" && device.UUID != "" && !seen[key] {
					devices = append(devices, key)
					seen[key] = true
				}
			}
		}
	}

	return devices
}
