package neutree

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
)

func TestGrafanaAccessConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name      string
		overrides map[string]interface{}
		arg       string
	}{
		{name: "default internal proxy", arg: "--grafana-url=http://neutree-grafana:80"},
		{
			name:      "explicit upstream address",
			overrides: map[string]interface{}{"system": map[string]interface{}{"grafana": map[string]interface{}{"url": "https://grafana.example.com"}}},
			arg:       "--grafana-url=https://grafana.example.com",
		},
		{
			name: "public root URL is not an upstream",
			overrides: map[string]interface{}{"grafana": map[string]interface{}{
				"grafana.ini": map[string]interface{}{"server": map[string]interface{}{"root_url": "https://neutree.example.com/api/v1/grafana/"}},
			}},
			arg: "--grafana-url=http://neutree-grafana:80",
		},
		{
			name: "external proxy without bundled Grafana",
			overrides: map[string]interface{}{
				"grafana": map[string]interface{}{"enabled": false},
				"system": map[string]interface{}{"grafana": map[string]interface{}{
					"url": "https://external.example.com",
				}},
			},
			arg: "--grafana-url=https://external.example.com",
		},
		{name: "disabled", overrides: map[string]interface{}{"grafana": map[string]interface{}{"enabled": false}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resources := renderChart(t, tc.overrides)
			var api appsv1.Deployment
			renderedObject(t, resources, "Deployment", "neutree-api", &api)
			var args []string
			for _, arg := range api.Spec.Template.Spec.Containers[0].Args {
				if strings.HasPrefix(arg, "--grafana-") {
					args = append(args, arg)
				}
			}
			if tc.arg == "" {
				assert.Empty(t, args)
			} else {
				assert.Equal(t, []string{tc.arg}, args)
			}
			if tc.overrides == nil {
				var grafana corev1.ConfigMap
				renderedObject(t, resources, "ConfigMap", "neutree-grafana", &grafana)
				assert.Regexp(t, `(?m)^root_url\s*=\s*/api/v1/grafana/\s*$`, grafana.Data["grafana.ini"])
				assert.Regexp(t, `(?m)^serve_from_sub_path\s*=\s*false\s*$`, grafana.Data["grafana.ini"])
			}
		})
	}
}

func TestGrafanaProxyDoesNotRemoveOtherLoadBalancers(t *testing.T) {
	resources := renderChart(t, nil)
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
