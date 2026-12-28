package neutree

import (
	"testing"

	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/chartutil"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/fake"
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

	require.Equal(t, corev1.ServiceTypeLoadBalancer, proxy.Spec.Type)
	require.Equal(t, map[string]string{"app.kubernetes.io/component": "neutree-gateway"}, proxy.Spec.Selector)
	require.Equal(t, []corev1.ServicePort{{Name: "kong-proxy", Port: 80, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromInt32(8000)}}, proxy.Spec.Ports)
	require.Equal(t, map[string]string{"app.kubernetes.io/component": "neutree-kong"}, internal.Spec.Selector)
	require.Equal(t, int32(8000), internal.Spec.Ports[0].Port)
	renderedObject(t, resources, "Service", "neutree-gateway-metrics", &metrics)
	require.Equal(t, proxy.Spec.Selector, metrics.Spec.Selector)
	require.Equal(t, int32(8000), metrics.Spec.Ports[0].Port)
	require.Equal(t, intstr.FromString("http"), metrics.Spec.Ports[0].TargetPort)
	var deployment appsv1.Deployment
	renderedObject(t, resources, "Deployment", "neutree-gateway", &deployment)
	require.Equal(t, int32(8000), deployment.Spec.Template.Spec.Containers[0].Ports[0].ContainerPort)
	require.NotContains(t, deployment.Spec.Template.Spec.Containers[0].Args, "--trace-body-limit-bytes=0")
}

type lookupClient struct{ dynamic.Interface }

func (c lookupClient) GetClientFor(apiVersion, kind string) (dynamic.NamespaceableResourceInterface, bool, error) {
	resource, _ := meta.UnsafeGuessKindToResource(schema.FromAPIVersionAndKind(apiVersion, kind))
	return c.Resource(resource), true, nil
}

func TestGatewayCutover(t *testing.T) {
	const component = "app.kubernetes.io/component"
	for _, tc := range []struct {
		name, live, want string
		cutover          bool
	}{
		{"fresh install", "", "neutree-gateway", false},
		{"upgrade from Kong", "neutree-kong", "neutree-kong", true},
		{"already switched", "neutree-gateway", "neutree-gateway", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := chartutil.ReleaseOptions{Name: "neutree", Namespace: "test", Revision: 1, IsInstall: tc.live == "", IsUpgrade: tc.live != ""}
			scheme := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(scheme))
			var objects []runtime.Object
			if tc.live != "" {
				objects = append(objects, &corev1.Service{
					ObjectMeta: metav1.ObjectMeta{Name: "neutree-kong-proxy", Namespace: release.Namespace},
					Spec:       corev1.ServiceSpec{Selector: map[string]string{component: tc.live}},
				})
			}
			client := lookupClient{fake.NewSimpleDynamicClient(scheme, objects...)}
			values := schedulingOverrides()
			values["victorialogs"] = map[string]interface{}{"enabled": false}
			resources, err := renderChartWithLookup(values, release, true, client)
			require.NoError(t, err)
			var proxy corev1.Service
			renderedObject(t, resources, "Service", "neutree-kong-proxy", &proxy)
			require.Equal(t, tc.want, proxy.Spec.Selector[component])
			require.Equal(t, intstr.FromInt32(8000), proxy.Spec.Ports[0].TargetPort)
			var gateway appsv1.Deployment
			renderedObject(t, resources, "Deployment", "neutree-gateway", &gateway)
			require.Contains(t, gateway.Spec.Template.Spec.Containers[0].Args, "--trace-body-limit-bytes=0")
			require.Equal(t, tc.cutover, hasObject(resources, "Job", "neutree-gateway-cutover"))
			if tc.cutover {
				var job batchv1.Job
				renderedObject(t, resources, "Job", "neutree-gateway-cutover", &job)
				require.Equal(t, "post-upgrade,post-rollback", job.Annotations["helm.sh/hook"])
				pod := job.Spec.Template.Spec
				require.Equal(t, "control-plane", pod.NodeSelector["neutree.test/pool"])
				require.NotEmpty(t, pod.Tolerations)
				require.NotNil(t, pod.Affinity)
			}
		})
	}
}
