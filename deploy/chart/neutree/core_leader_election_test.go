package neutree

import (
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func renderedObject(t *testing.T, resources *unstructured.UnstructuredList, kind, name string, out interface{}) {
	t.Helper()

	for _, resource := range resources.Items {
		if resource.GetKind() == kind && resource.GetName() == name {
			require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(resource.Object, out))
			return
		}
	}

	t.Fatalf("%s %s not rendered", kind, name)
}

func TestCoreDeploymentLeaderElection(t *testing.T) {
	var deployment appsv1.Deployment
	renderedObject(t, renderChart(t, nil), "Deployment", "neutree-core", &deployment)

	require.Equal(t, int32(1), *deployment.Spec.Replicas)

	// New and old pods must overlap so the old leader hands the Lease over.
	require.Equal(t, appsv1.RollingUpdateDeploymentStrategyType, deployment.Spec.Strategy.Type)
	require.Equal(t, intstr.FromInt32(1), *deployment.Spec.Strategy.RollingUpdate.MaxSurge)
	require.Equal(t, intstr.FromInt32(0), *deployment.Spec.Strategy.RollingUpdate.MaxUnavailable)

	container := deployment.Spec.Template.Spec.Containers[0]
	require.Contains(t, container.Args, "--leader-elect-lease-name=neutree-core-leader")

	fieldRefs := map[string]string{}
	for _, env := range container.Env {
		if env.ValueFrom != nil && env.ValueFrom.FieldRef != nil {
			fieldRefs[env.Name] = env.ValueFrom.FieldRef.FieldPath
		}
	}
	require.Equal(t, "metadata.name", fieldRefs["POD_NAME"])
	require.Equal(t, "metadata.namespace", fieldRefs["POD_NAMESPACE"])
}

// neutree-api writes leases that neutree-core cleans up, so both need the
// lease permissions of the same service account.
func TestAPIDeploymentLeaseNamespace(t *testing.T) {
	var api, core appsv1.Deployment
	resources := renderChart(t, nil)
	renderedObject(t, resources, "Deployment", "neutree-api", &api)
	renderedObject(t, resources, "Deployment", "neutree-core", &core)

	require.Equal(t, core.Spec.Template.Spec.ServiceAccountName, api.Spec.Template.Spec.ServiceAccountName)
}

func TestCoreDeploymentReplicaCount(t *testing.T) {
	var deployment appsv1.Deployment
	renderedObject(t, renderChart(t, map[string]interface{}{
		"core": map[string]interface{}{"replicaCount": 3},
	}), "Deployment", "neutree-core", &deployment)

	require.Equal(t, int32(3), *deployment.Spec.Replicas)
}

func TestCoreRoleAllowsLeaderLease(t *testing.T) {
	var role rbacv1.Role
	renderedObject(t, renderChart(t, nil), "Role", "neutree-role", &role)

	var leaseVerbs []string
	for _, rule := range role.Rules {
		for _, group := range rule.APIGroups {
			if group != "coordination.k8s.io" {
				continue
			}
			for _, resource := range rule.Resources {
				if resource == "leases" {
					leaseVerbs = append(leaseVerbs, rule.Verbs...)
				}
			}
		}
	}
	require.ElementsMatch(t, []string{"get", "list", "create", "update", "delete"}, leaseVerbs)
}

// Alert probes call the gateway from inside the cluster even when users reach
// it through an Ingress.
func TestCoreDeploymentProbesGatewayInCluster(t *testing.T) {
	var deployment appsv1.Deployment
	renderedObject(t, renderChart(t, map[string]interface{}{
		"kong": map[string]interface{}{"ingress": map[string]interface{}{"enabled": true, "host": "api.example.com"}},
	}), "Deployment", "neutree-core", &deployment)

	args := deployment.Spec.Template.Spec.Containers[0].Args
	require.Contains(t, args, "--gateway-proxy-url=http://api.example.com")
	require.Contains(t, args, "--gateway-internal-proxy-url=http://neutree-kong-proxy:80")
}

func TestCoreDeploymentBuiltinEngines(t *testing.T) {
	for _, tc := range []struct {
		name   string
		system map[string]interface{}
		want   string
	}{
		{"inherit core default", map[string]interface{}{}, ""},
		{"clear override", map[string]interface{}{"enableBuiltinEngines": nil}, ""},
		{"enable", map[string]interface{}{"enableBuiltinEngines": true}, "--enable-builtin-engines=true"},
		{"disable", map[string]interface{}{"enableBuiltinEngines": false}, "--enable-builtin-engines=false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core := renderedContainer(t, map[string]interface{}{"system": tc.system}, "neutree-core", "neutree-core")
			if tc.want == "" {
				for _, arg := range core.Args {
					require.NotContains(t, arg, "--enable-builtin-engines")
				}
				return
			}
			require.Contains(t, core.Args, tc.want)
		})
	}
}

// The alert flags are rendered only when set.
func TestCoreDeploymentAlertFlags(t *testing.T) {
	var deployment appsv1.Deployment
	renderedObject(t, renderChart(t, nil), "Deployment", "neutree-core", &deployment)

	for _, arg := range deployment.Spec.Template.Spec.Containers[0].Args {
		require.NotContains(t, arg, "console-external-url")
		require.NotContains(t, arg, "alert-webhook")
	}

	renderedObject(t, renderChart(t, map[string]interface{}{
		"core": map[string]interface{}{
			"consoleExternalURL": "https://console.example.com",
			"alertWebhook": map[string]interface{}{
				"denyCIDRs":  []interface{}{"10.9.0.0/16", "10.8.0.0/16"},
				"allowCIDRs": []interface{}{"127.0.0.0/8"},
			},
		},
	}), "Deployment", "neutree-core", &deployment)

	args := deployment.Spec.Template.Spec.Containers[0].Args
	require.Contains(t, args, "--console-external-url=https://console.example.com")
	require.Contains(t, args, "--alert-webhook-deny-cidrs=10.9.0.0/16,10.8.0.0/16")
	require.Contains(t, args, "--alert-webhook-allow-cidrs=127.0.0.0/8")
}
