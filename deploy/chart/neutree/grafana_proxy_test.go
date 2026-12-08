package neutree

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
)

func TestGrafanaAccessConfiguration(t *testing.T) {
	const external = "https://grafana.example.com"
	for _, tc := range []struct {
		name     string
		grafana  map[string]any
		upstream string
	}{
		{"explicit upstream overrides service", nil, external},
		{"external Grafana only", map[string]any{"enabled": false}, external},
		{"service disabled", map[string]any{"service": map[string]any{"enabled": false}}, ""},
		{"Grafana disabled", map[string]any{"enabled": false}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			overrides := map[string]any{"system": map[string]any{"grafana": map[string]any{"url": tc.upstream}}}
			if tc.grafana != nil {
				overrides["grafana"] = tc.grafana
			}
			resources := renderChart(t, overrides)
			args := containerArgs(t, resources, "Deployment", "neutree-api")
			if tc.upstream == "" {
				assert.NotContains(t, strings.Join(args, " "), "--grafana-url=")
			} else {
				assert.Contains(t, args, "--grafana-url="+tc.upstream)
			}
		})
	}
}

func TestGrafanaProxyDefaults(t *testing.T) {
	resources := renderChart(t, nil)
	assert.Contains(t, containerArgs(t, resources, "Deployment", "neutree-api"), "--grafana-url=http://neutree-grafana:80")
	var grafana corev1.ConfigMap
	renderedObject(t, resources, "ConfigMap", "neutree-grafana", &grafana)
	assert.Regexp(t, `(?m)^root_url\s*=\s*/api/v1/grafana/\s*$`, grafana.Data["grafana.ini"])
	assert.Regexp(t, `(?m)^serve_from_sub_path\s*=\s*false\s*$`, grafana.Data["grafana.ini"])
	for _, tc := range []struct {
		name string
		kind corev1.ServiceType
	}{
		{"neutree-grafana", corev1.ServiceTypeClusterIP},
		{"neutree-kong-proxy", corev1.ServiceTypeLoadBalancer},
		{"neutree-victoria-metrics-cluster-vminsert", corev1.ServiceTypeLoadBalancer},
	} {
		var service corev1.Service
		renderedObject(t, resources, "Service", tc.name, &service)
		assert.Equal(t, tc.kind, service.Spec.Type, tc.name)
	}
}
