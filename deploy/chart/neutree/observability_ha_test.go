package neutree

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/chartutil"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/yaml"
)

const vmFullname = "neutree-victoria-metrics-cluster"

// haOverlay loads values-ha.yaml the way `helm -f values-ha.yaml` would.
func haOverlay(t *testing.T) map[string]interface{} {
	t.Helper()

	return haValues(nil)
}

func hasObject(resources *unstructured.UnstructuredList, kind, name string) bool {
	for _, r := range resources.Items {
		if r.GetKind() == kind && r.GetName() == name {
			return true
		}
	}

	return false
}

func containerArgs(t *testing.T, resources *unstructured.UnstructuredList, kind, name string) []string {
	t.Helper()

	containers := podSpec(t, resources, kind, name).Containers
	require.NotEmpty(t, containers, name)

	return containers[0].Args
}

func TestVMAgentSingleModeUnchanged(t *testing.T) {
	resources := renderChart(t, nil)

	var deployment appsv1.Deployment
	renderedObject(t, resources, "Deployment", "neutree-vmagent", &deployment)
	require.Equal(t, int32(1), *deployment.Spec.Replicas)
	require.Equal(t, appsv1.RecreateDeploymentStrategyType, deployment.Spec.Strategy.Type)
	require.True(t, hasObject(resources, "PersistentVolumeClaim", "neutree-vmagent-pvc"))
	require.NotContains(t, containerArgs(t, resources, "Deployment", "neutree-vmagent"), "--promscrape.cluster.name=$(POD_NAME)")
	require.Nil(t, podSpec(t, resources, "Deployment", "neutree-vmagent").Containers[0].ReadinessProbe)
}

func TestVMAgentHAMode(t *testing.T) {
	resources := renderChart(t, haValues(nil))

	var deployment appsv1.Deployment
	renderedObject(t, resources, "Deployment", "neutree-vmagent", &deployment)
	require.Equal(t, int32(2), *deployment.Spec.Replicas)
	require.Equal(t, appsv1.RollingUpdateDeploymentStrategyType, deployment.Spec.Strategy.Type)
	require.Equal(t, intstr.FromInt32(0), *deployment.Spec.Strategy.RollingUpdate.MaxSurge)
	requireHostnameAntiAffinity(t, deployment.Spec.Template.Spec.Affinity, "neutree-vmagent", "vmagent")

	args := containerArgs(t, resources, "Deployment", "neutree-vmagent")
	require.Contains(t, args, "--promscrape.cluster.name=$(POD_NAME)")
	require.Contains(t, args, "--remoteWrite.tmpDataPath=/vmagentdata")
	require.Equal(t, "/health", deployment.Spec.Template.Spec.Containers[0].ReadinessProbe.HTTPGet.Path)

	// The RWO volume would pin both replicas to one node; it is not rendered.
	require.False(t, hasObject(resources, "PersistentVolumeClaim", "neutree-vmagent-pvc"))

	for _, v := range deployment.Spec.Template.Spec.Volumes {
		if v.Name == "vmagentdata" {
			require.NotNil(t, v.EmptyDir)
			require.Nil(t, v.PersistentVolumeClaim)
		}
	}

	var pdb policyv1.PodDisruptionBudget
	renderedObject(t, resources, "PodDisruptionBudget", "neutree-vmagent", &pdb)
	require.Equal(t, map[string]string{"app.kubernetes.io/component": "neutree-vmagent"}, pdb.Spec.Selector.MatchLabels)
}

func TestVMAgentHAReplicaCountOverride(t *testing.T) {
	resources := renderChart(t, haValues(map[string]interface{}{
		"vmagent": map[string]interface{}{"replicaCount": 3},
	}))

	var deployment appsv1.Deployment
	renderedObject(t, resources, "Deployment", "neutree-vmagent", &deployment)
	require.Equal(t, int32(3), *deployment.Spec.Replicas)
}

func TestVectorBufferHeartbeat(t *testing.T) {
	render := func(values map[string]interface{}) (map[string]interface{}, map[string]map[string]interface{}) {
		var cm corev1.ConfigMap
		renderedObject(t, renderChart(t, values), "ConfigMap", "neutree-vector", &cm)

		var config struct {
			Sources map[string]interface{}            `json:"sources"`
			Sinks   map[string]map[string]interface{} `json:"sinks"`
		}
		require.NoError(t, yaml.Unmarshal([]byte(cm.Data["vector.yml"]), &config))

		return config.Sources, config.Sinks
	}

	for name, values := range map[string]map[string]interface{}{"single": nil, "ha": haValues(nil)} {
		sources, sinks := render(values)
		require.Contains(t, sources, "buffer_heartbeat", name)

		for sink, inputs := range map[string][]interface{}{
			"postgrest_rpc":         {"prepare_postgrest_payload", "prepare_usage_heartbeat"},
			"ai_trace_victorialogs": {"prepare_trace_payload", "prepare_trace_heartbeat"},
		} {
			s, ok := sinks[sink]
			require.True(t, ok, "%s: %s rendered", name, sink)
			require.Equal(t, "disk", s["buffer"].(map[string]interface{})["type"], "%s: %s", name, sink)
			require.Equal(t, inputs, s["inputs"], "%s: %s", name, sink)
		}
	}
}

func TestMetricsQueryURLs(t *testing.T) {
	const customService = "helm-release-001-victoria-metrics-cluster-vmselect"

	cases := []struct {
		name, release, api, service string
		values                      map[string]interface{}
		externalAPI                 string
		disabled                    bool
	}{
		{name: "default release", release: "neutree", api: "neutree-api", service: vmFullname + "-vmselect"},
		{name: "custom release", release: "helm-release-001", api: "helm-release-001-neutree-api", service: customService},
		{name: "custom release HA", release: "helm-release-001", api: "helm-release-001-neutree-api", service: customService, values: haValues(nil)},
		{
			name: "independent names and query port", release: "neutree", api: "custom-parent-api", service: "custom-select",
			values: map[string]interface{}{
				"fullnameOverride": "custom-parent",
				"victoria-metrics-cluster": map[string]interface{}{
					"vmselect": map[string]interface{}{
						"fullnameOverride": "custom-select",
						"service":          map[string]interface{}{"servicePort": 9481},
					},
				},
			},
		},
		{
			name: "external API only", release: "helm-release-001", api: "helm-release-001-neutree-api", service: customService,
			values:      map[string]interface{}{"metrics": map[string]interface{}{"queryUrl": "https://example.org/prom/"}},
			externalAPI: "https://example.org/prom",
		},
		{
			name: "disabled dependency", release: "neutree", api: "neutree-api", service: vmFullname + "-vmselect",
			values:   map[string]interface{}{"victoria-metrics-cluster": map[string]interface{}{"enabled": false}},
			disabled: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resources, err := renderChartForRelease(tc.values, chartutil.ReleaseOptions{
				Name: tc.release, Namespace: "default", Revision: 1, IsInstall: true,
			})
			require.NoError(t, err)
			port := int32(8481)
			if tc.disabled {
				require.False(t, hasObject(resources, "Service", tc.service))
			} else {
				var service corev1.Service
				renderedObject(t, resources, "Service", tc.service, &service)
				require.NotEmpty(t, service.Spec.Ports)
				port = service.Spec.Ports[0].Port
			}

			var config corev1.ConfigMap
			renderedObject(t, resources, "ConfigMap", "grafana-datasources", &config)

			var provisioning struct {
				Datasources []struct{ URL string }
			}
			require.NoError(t, yaml.Unmarshal([]byte(config.Data["datasources.yaml"]), &provisioning))
			require.Len(t, provisioning.Datasources, 1)
			queryURL := fmt.Sprintf("http://%s:%d/select/0/prometheus", tc.service, port)
			assert.Equal(t, queryURL, provisioning.Datasources[0].URL)

			args := containerArgs(t, resources, "Deployment", tc.api)
			if tc.disabled {
				require.NotContains(t, strings.Join(args, " "), "--metrics-url=")
				return
			}
			if tc.externalAPI != "" {
				queryURL = tc.externalAPI
			}
			require.Contains(t, args, "--metrics-url="+queryURL)
		})
	}
}

func TestMonitoringSubchartURLs(t *testing.T) {
	cases := []struct {
		name, writeURL, grafanaURL string
		vminsert, grafana          map[string]interface{}
	}{
		{
			name: "service names and ports",
			vminsert: map[string]interface{}{
				"fullnameOverride": `writer-{{ .appKey | default "metrics" }}`,
				"service":          map[string]interface{}{"servicePort": 9480},
			},
			grafana: map[string]interface{}{
				"nameOverride": "dash",
				"service":      map[string]interface{}{"port": 8090},
			},
			writeURL:   "http://writer-vminsert:9480/insert/0/prometheus/",
			grafanaURL: "http://neutree-dash:8090",
		},
		{
			name: "ingress and separate public Grafana URL",
			vminsert: map[string]interface{}{
				"ingress": map[string]interface{}{
					"enabled": true,
					"hosts": []interface{}{
						map[string]interface{}{"name": "{{ .Chart.Name }}.example.org", "path": "/insert"},
					},
				},
			},
			grafana: map[string]interface{}{
				"grafana.ini": map[string]interface{}{
					"server": map[string]interface{}{"root_url": "https://{{ .Chart.Name }}.example.org"},
				},
			},
			writeURL:   "http://victoria-metrics-cluster.example.org/insert/0/prometheus/",
			grafanaURL: "http://neutree-grafana:80",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resources := renderChart(t, map[string]interface{}{
				"victoria-metrics-cluster": map[string]interface{}{"vminsert": tc.vminsert},
				"grafana":                  tc.grafana,
			})
			assert.Contains(t, containerArgs(t, resources, "Deployment", "neutree-core"), "--metrics-remote-write-url="+tc.writeURL)
			assert.Contains(t, containerArgs(t, resources, "Deployment", "neutree-vmagent"), "--remoteWrite.url="+tc.writeURL)
			assert.Contains(t, containerArgs(t, resources, "Deployment", "neutree-api"), "--grafana-url="+tc.grafanaURL)
		})
	}
}

func TestHAOverlayVictoriaMetrics(t *testing.T) {
	resources := renderChart(t, haOverlay(t))

	for _, c := range []struct {
		kind, app string
		args      []string
	}{
		{"Deployment", "vminsert", []string{"--replicationFactor=2", "--maxLabelsPerTimeseries=64"}},
		{"Deployment", "vmselect", []string{"--replicationFactor=2", "--dedup.minScrapeInterval=5s"}},
		{"StatefulSet", "vmstorage", []string{"--dedup.minScrapeInterval=5s"}},
	} {
		name := vmFullname + "-" + c.app

		var obj struct {
			Spec struct {
				Replicas *int32                 `json:"replicas"`
				Template corev1.PodTemplateSpec `json:"template"`
			} `json:"spec"`
		}
		renderedObject(t, resources, c.kind, name, &obj)
		require.Equal(t, int32(3), *obj.Spec.Replicas, name)

		args := containerArgs(t, resources, c.kind, name)
		for _, a := range c.args {
			require.Contains(t, args, a, name)
		}

		terms := obj.Spec.Template.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution
		require.Len(t, terms, 1, name)
		require.Equal(t, c.app, terms[0].LabelSelector.MatchLabels["app"], name)

		var pdb policyv1.PodDisruptionBudget
		renderedObject(t, resources, "PodDisruptionBudget", name, &pdb)
		require.Equal(t, intstr.FromInt32(1), *pdb.Spec.MaxUnavailable, name)
	}

	// Rolling must not surge: the anti-affinity leaves no node for a fourth pod.
	for _, app := range []string{"vminsert", "vmselect"} {
		var d appsv1.Deployment
		renderedObject(t, resources, "Deployment", vmFullname+"-"+app, &d)
		require.Equal(t, intstr.FromInt32(0), *d.Spec.Strategy.RollingUpdate.MaxSurge, app)
		// Without a preStop pause the pod refuses connections before it leaves the Service.
		require.Equal(t, int64(5), d.Spec.Template.Spec.Containers[0].Lifecycle.PreStop.Sleep.Seconds, app)
	}

	// vminsert and vmselect address all three storage nodes.
	storageNodes := 0

	for _, a := range containerArgs(t, resources, "Deployment", vmFullname+"-vminsert") {
		if len(a) > len("--storageNode=") && a[:len("--storageNode=")] == "--storageNode=" {
			storageNodes++
		}
	}

	require.Equal(t, 3, storageNodes)
}

func TestHAOverlayGrafanaDatabase(t *testing.T) {
	resources := renderChart(t, haOverlay(t))

	var deployment appsv1.Deployment
	renderedObject(t, resources, "Deployment", "neutree-grafana", &deployment)
	require.Equal(t, int32(2), *deployment.Spec.Replicas)
	require.Equal(t, appsv1.RollingUpdateDeploymentStrategyType, deployment.Spec.Strategy.Type)
	require.False(t, hasObject(resources, "PersistentVolumeClaim", "neutree-grafana"))

	env := map[string]corev1.EnvVar{}
	for _, e := range deployment.Spec.Template.Spec.Containers[0].Env {
		env[e.Name] = e
	}

	require.Equal(t, "postgres", env["GF_DATABASE_TYPE"].Value)

	for name, key := range map[string]string{"GF_DATABASE_HOST": "host", "GF_DATABASE_USER": "username", "GF_DATABASE_PASSWORD": "password"} {
		ref := env[name].ValueFrom.SecretKeyRef
		require.Equal(t, "neutree-grafana-db", ref.Name, name)
		require.Equal(t, key, ref.Key, name)
	}

	var secret corev1.Secret
	renderedObject(t, resources, "Secret", "neutree-grafana-db", &secret)
	require.Equal(t, "neutree-pg-rw:5432", secret.StringData["host"])
	require.Equal(t, "grafana", secret.StringData["username"])
	require.Len(t, secret.StringData["password"], 32)

	var pdb policyv1.PodDisruptionBudget
	renderedObject(t, resources, "PodDisruptionBudget", "neutree-grafana", &pdb)

	// The migration Job creates the database: a CloudNativePG Database would
	// hang helm uninstall on its finalizer once the operator is gone.
	require.False(t, hasObject(resources, "Database", "neutree-grafana"))
	require.Len(t, dbResources(t, resources), 1)
	jobEnv := migrationEnv(t, resources)
	require.Equal(t, "grafana", jobEnv["GRAFANA_DATABASE"])
	require.Equal(t, "grafana", jobEnv["GRAFANA_USER"])

	roles, _, err := unstructured.NestedSlice(renderedCluster(t, resources), "managed", "roles")
	require.NoError(t, err)
	require.Len(t, roles, 1)
	require.Equal(t, "grafana", roles[0].(map[string]interface{})["name"])
}

func TestGrafanaDatabaseExplicitPassword(t *testing.T) {
	resources := renderChart(t, map[string]interface{}{
		"grafanaDatabase": map[string]interface{}{"enabled": true, "password": "fixed"},
	})

	var secret corev1.Secret
	renderedObject(t, resources, "Secret", "neutree-grafana-db", &secret)
	require.Equal(t, "fixed", secret.StringData["password"])
}

func TestSingleModeObservabilityUnchanged(t *testing.T) {
	resources := renderChart(t, nil)

	require.Contains(t, containerArgs(t, resources, "Deployment", vmFullname+"-vminsert"), "--maxLabelsPerTimeseries=64")
	require.False(t, hasObject(resources, "Secret", "neutree-grafana-db"))
	require.NotContains(t, migrationEnv(t, resources), "GRAFANA_DATABASE")
	require.True(t, hasObject(resources, "PersistentVolumeClaim", "neutree-grafana"))

	_, found, err := unstructured.NestedSlice(renderedCluster(t, resources), "managed", "roles")
	require.NoError(t, err)
	require.False(t, found)

	for _, app := range []string{"vminsert", "vmselect"} {
		var deployment appsv1.Deployment
		renderedObject(t, resources, "Deployment", vmFullname+"-"+app, &deployment)
		require.Equal(t, int32(1), *deployment.Spec.Replicas, app)
	}
}

func TestHAWithoutOverlayFails(t *testing.T) {
	_, err := renderChartWithError(map[string]interface{}{"ha": map[string]interface{}{"enabled": true}})
	require.Error(t, err)
	require.Contains(t, err.Error(), "victoria-metrics-cluster.vmstorage.replicaCount < 2")
	require.Contains(t, err.Error(), "grafana.replicas < 2")
	require.Contains(t, err.Error(), "-f <chart>/values-ha.yaml")

	// Subcharts turned off need nothing from the overlay.
	_, err = renderChartWithError(map[string]interface{}{
		"ha":                       map[string]interface{}{"enabled": true},
		"victoria-metrics-cluster": map[string]interface{}{"enabled": false},
		"grafana":                  map[string]interface{}{"enabled": false},
	})
	require.NoError(t, err)
}

func TestHAOverlayGrafanaMustUsePostgres(t *testing.T) {
	_, err := renderChartWithError(haValues(map[string]interface{}{
		"grafanaDatabase": map[string]interface{}{"enabled": false},
	}))
	require.Error(t, err)
	require.Contains(t, err.Error(), "Grafana does not use the PostgreSQL database")
}

func TestOverlayWithHADisabledFails(t *testing.T) {
	values := haValues(nil)
	values["ha"] = map[string]interface{}{"enabled": false, "overlay": true}

	_, err := renderChartWithError(values)
	require.Error(t, err)
	require.Contains(t, err.Error(), "values-ha.yaml is for ha.enabled=true")
}
