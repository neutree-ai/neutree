package proxy

import (
	"maps"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/neutree-ai/neutree/internal/icp/state"
)

const unknownLabel = "unknown"

type routeMetrics struct {
	server                    *Server
	instance                  string
	completed                 *prometheus.CounterVec
	duration                  *prometheus.HistogramVec
	inflight, limit, compiled *prometheus.Desc
	handler                   http.Handler
}

func newRouteMetrics(server *Server) *routeMetrics {
	instance, _ := os.Hostname()
	labels := []string{"endpoint", "virtual_model", "gateway_instance", "upstream", "upstream_model"}
	request := append(append([]string{}, labels...), "request_mode")
	m := &routeMetrics{server: server, instance: instance,
		completed: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "neutree_route_completed_requests_total", Help: "Completed logical requests."},
			append(request, "status_code")),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "neutree_route_request_duration_seconds", Help: "Duration of successful logical requests.",
			Buckets: []float64{0.5, 1, 2, 3, 5, 10, 15, 20, 30, 45, 60, 90, 120, 180, 300, 600}}, request),
		inflight: prometheus.NewDesc("neutree_route_inflight", "Active upstream attempts.", labels, nil),
		limit:    prometheus.NewDesc("neutree_route_inflight_limit", "Configured target concurrency limit.", labels, nil),
		compiled: prometheus.NewDesc("neutree_route_compiled_targets", "Targets in the published route.", labels[:3], nil),
	}
	reg := prometheus.NewRegistry()
	reg.MustRegister(m, m.completed, m.duration)
	m.handler = promhttp.HandlerFor(reg, promhttp.HandlerOpts{})

	return m
}

func (m *routeMetrics) Describe(ch chan<- *prometheus.Desc) {
	ch <- m.inflight
	ch <- m.limit
	ch <- m.compiled
}

func (m *routeMetrics) Collect(ch chan<- prometheus.Metric) {
	cfg := m.server.Store.Config()
	if cfg == nil {
		return
	}

	leases := &m.server.leases
	leases.mu.Lock()
	active := maps.Clone(leases.active)
	leases.mu.Unlock()

	limits := make(map[targetKey]int)

	for route, r := range cfg.Routes {
		for _, model := range r.ModelRoutes {
			ch <- prometheus.MustNewConstMetric(m.compiled, prometheus.GaugeValue, float64(len(model.Targets)), route, model.Model, m.instance)

			for _, t := range model.Targets {
				k := targetKey{route, model.Model, t.Upstream, t.UpstreamModel}
				// Entries sharing a lease can use the largest configured capacity;
				// a zero limit allows the shared target to grow without a cap.
				if prev, ok := limits[k]; !ok || t.MaxInflightRequests == 0 || prev != 0 && t.MaxInflightRequests > prev {
					limits[k] = t.MaxInflightRequests
				}
			}
		}
	}

	for k, limit := range limits {
		labels := []string{k.route, k.model, m.instance, k.provider, k.upstreamModel}
		ch <- prometheus.MustNewConstMetric(m.limit, prometheus.GaugeValue, float64(limit), labels...)
		ch <- prometheus.MustNewConstMetric(m.inflight, prometheus.GaugeValue, float64(active[k]), labels...)

		delete(active, k)
	}

	for k, n := range active {
		ch <- prometheus.MustNewConstMetric(m.inflight, prometheus.GaugeValue, float64(n), k.route, k.model, m.instance, k.provider, k.upstreamModel)
	}
}

type metricsPlugin struct {
	metrics *routeMetrics
	key     string
	started time.Time
}

func (p metricsPlugin) OnComplete(rc *RequestContext) {
	route, known := rc.Config.Routes[p.key]
	if !known {
		p.key = unknownLabel
	}

	model, provider, upModel := metricTarget(route, rc)

	mode := unknownLabel
	if rc.Model != "" {
		mode = "non_stream"
		if rc.Envelope.Stream {
			mode = "stream"
		}
	}

	labels := []string{p.key, model, p.metrics.instance, provider, upModel, mode}
	p.metrics.completed.WithLabelValues(append(labels, strconv.Itoa(rc.Status))...).Inc()

	if rc.Status/100 == 2 {
		p.metrics.duration.WithLabelValues(labels...).Observe(time.Since(p.started).Seconds())
	}
}

// Bound series to configured names, including for rejected requests.
func metricTarget(route state.Route, rc *RequestContext) (string, string, string) {
	for _, m := range route.ModelRoutes {
		if m.Model != rc.Model {
			continue
		}

		for _, t := range m.Targets {
			if t.Upstream == rc.Upstream && t.UpstreamModel == rc.UpstreamModel {
				return m.Model, t.Upstream, t.UpstreamModel
			}
		}

		return m.Model, "", ""
	}

	return unknownLabel, "", ""
}

func (s *Server) serveMetrics(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path != "/metrics" {
		return false
	}

	if s.Options.Mode == Cluster {
		s.metrics(w)
		return true
	}

	if s.frontMetrics != nil && r.Method == http.MethodGet {
		s.frontMetrics.handler.ServeHTTP(w, r)
		return true
	}

	return false
}
