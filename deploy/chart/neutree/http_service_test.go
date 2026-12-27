package neutree

import (
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func TestAPIServiceHTTPPorts(t *testing.T) {
	for _, tc := range []struct {
		name        string
		serviceType corev1.ServiceType
		nodePort    int32
	}{
		{"default", corev1.ServiceTypeClusterIP, 0},
		{"fixed legacy node port", corev1.ServiceTypeNodePort, 30300},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resources := renderChart(t, map[string]interface{}{
				"api": map[string]interface{}{
					"service": map[string]interface{}{"type": string(tc.serviceType), "nodePort": tc.nodePort},
					"ingress": map[string]interface{}{"enabled": true, "host": "api.example.com"},
				},
			})
			var service corev1.Service
			renderedObject(t, resources, "Service", "neutree-api-service", &service)
			require.Equal(t, tc.serviceType, service.Spec.Type)
			require.Equal(t, []corev1.ServicePort{
				{Name: "http", Port: 3000, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromString("http"), NodePort: tc.nodePort},
				{Name: "http-standard", Port: 80, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromString("http")},
			}, service.Spec.Ports)
			var ingress networkingv1.Ingress
			renderedObject(t, resources, "Ingress", "neutree-api", &ingress)
			backend := ingress.Spec.Rules[0].HTTP.Paths[0].Backend.Service
			require.Equal(t, service.Name, backend.Name)
			require.Equal(t, networkingv1.ServiceBackendPort{Number: 80}, backend.Port)
		})
	}
}

func TestCalloutServiceHTTPPort(t *testing.T) {
	resources := renderChart(t, nil)
	var service corev1.Service
	renderedObject(t, resources, "Service", "neutree-callout-service", &service)
	require.Equal(t, corev1.ServiceTypeClusterIP, service.Spec.Type)
	require.Equal(t, []corev1.ServicePort{{Name: "http", Port: 8090, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromString("http")}}, service.Spec.Ports)
}

func TestGatewayServiceWiring(t *testing.T) {
	resources := renderChart(t, nil)

	var proxy, internal, metrics corev1.Service
	renderedObject(t, resources, "Service", "neutree-kong-proxy", &proxy)
	renderedObject(t, resources, "Service", "neutree-kong-internal", &internal)
	renderedObject(t, resources, "Service", "neutree-gateway-metrics", &metrics)

	require.Equal(t, corev1.ServiceTypeLoadBalancer, proxy.Spec.Type)
	require.Equal(t, map[string]string{"app.kubernetes.io/component": "neutree-gateway"}, proxy.Spec.Selector)
	require.Equal(t, []corev1.ServicePort{{Name: "kong-proxy", Port: 80, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromString("http")}}, proxy.Spec.Ports)
	require.Equal(t, map[string]string{"app.kubernetes.io/component": "neutree-kong"}, internal.Spec.Selector)
	require.Equal(t, int32(8000), internal.Spec.Ports[0].Port)
	require.Equal(t, map[string]string{"app.kubernetes.io/component": "neutree-gateway"}, metrics.Spec.Selector)
	var deployment appsv1.Deployment
	renderedObject(t, resources, "Deployment", "neutree-gateway", &deployment)
	require.Equal(t, int32(8080), deployment.Spec.Template.Spec.Containers[0].Ports[0].ContainerPort)
}
