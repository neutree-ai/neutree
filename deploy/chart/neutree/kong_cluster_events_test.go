package neutree

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

// Every container that starts Kong against the database loads the patched
// cluster_events strategy (NEU-1011) ahead of Kong's own copy.
func TestKongLoadsClusterEventsStrategyOverride(t *testing.T) {
	resources := renderChart(t, nil)

	var configMap corev1.ConfigMap
	renderedObject(t, resources, "ConfigMap", "neutree-kong-cluster-events", &configMap)
	require.Contains(t, configMap.Data["postgres.lua"], "LOCK TABLE cluster_events IN SHARE MODE")

	var volumeSource string
	for _, v := range podSpec(t, resources, "Deployment", "neutree-kong").Volumes {
		if v.Name == "kong-cluster-events" && v.ConfigMap != nil {
			volumeSource = v.ConfigMap.Name
		}
	}
	require.Equal(t, "neutree-kong-cluster-events", volumeSource)

	containers := map[string]corev1.Container{}
	for _, c := range podContainers(t, resources, "Deployment", "neutree-kong") {
		containers[c.Name] = c
	}

	for _, name := range []string{"wait-for-db", "proxy"} {
		container, ok := containers[name]
		require.True(t, ok, name)
		require.Contains(t, container.Env, corev1.EnvVar{Name: "LUA_PATH", Value: "/neutree-kong-plugin/?.lua;;"}, name)
		require.Contains(t, container.VolumeMounts, corev1.VolumeMount{
			Name:      "kong-cluster-events",
			MountPath: "/neutree-kong-plugin/kong/cluster_events/strategies",
		}, name)
	}
}
