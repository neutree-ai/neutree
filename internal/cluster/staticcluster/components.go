package staticcluster

import (
	"encoding/json"
	"fmt"
	"strings"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/cluster/staticcomponent"
	clusterversion "github.com/neutree-ai/neutree/internal/cluster/version"
	"github.com/neutree-ai/neutree/internal/util"
)

const (
	rayHeadComponentName    = "ray-head"
	rayWorkerComponentName  = "ray-worker"
	rayRuntimeWarmImageName = "ray-runtime"
	rayDockerConfigHostDir  = "/etc/neutree/docker"
	rayDockerConfigMountDir = "/root/.docker"
)

func buildNodeComponents(
	cluster *v1.StaticNodeCluster,
	node *v1.StaticNode,
	profile *v1.AcceleratorProfile,
	metricsRemoteWriteURL string,
) ([]v1.NodeComponentSpec, error) {
	role := v1.StaticNodeRoleWorker
	if node != nil && node.Spec != nil {
		role = node.Spec.Role
	}

	rotateLogs, err := clusterversion.SupportsStaticLogRotation(cluster.Spec.Version)
	if err != nil {
		return nil, fmt.Errorf("invalid cluster version %q: %w", cluster.Spec.Version, err)
	}

	components := []v1.NodeComponentSpec{buildRayComponent(cluster, node, role, profile, rotateLogs)}

	metricsComponents, err := buildMetricsComponents(cluster, node, role, profile, metricsRemoteWriteURL)
	if err != nil {
		return nil, err
	}

	components = append(components, metricsComponents...)

	if rotateLogs {
		options := []string{"--log-driver=json-file", "--log-opt=max-size=10m", "--log-opt=max-file=3"}

		for index := range components {
			component := &components[index]
			component.DockerRunOptions = append(component.DockerRunOptions, options...)
		}
	}

	return components, nil
}

func withComponentConfigHashes(components []v1.NodeComponentSpec) []v1.NodeComponentSpec {
	return staticcomponent.WithHashes(components)
}

func buildRayComponent(
	cluster *v1.StaticNodeCluster,
	node *v1.StaticNode,
	role v1.StaticNodeRole,
	profile *v1.AcceleratorProfile,
	rotateLogs bool,
) v1.NodeComponentSpec {
	image := buildRayRuntimeImage(cluster, clusterRuntimeImageSuffix(profile))
	env := rayRuntimeEnv(profile, rotateLogs)
	dockerRunOptions := rayRuntimeDockerRunOptions(profile)
	command := []string{"/bin/bash", "-lc"}

	if role == v1.StaticNodeRoleHead {
		return v1.NodeComponentSpec{
			Name:             rayHeadComponentName,
			Image:            image,
			Command:          command,
			Args:             []string{rayStartCommand(cluster, node, role)},
			Env:              env,
			DockerRunOptions: dockerRunOptions,
			HealthCheck: &v1.NodeComponentHealthCheck{
				Port: v1.RayletMetricsPort,
			},
		}
	}

	return v1.NodeComponentSpec{
		Name:             rayWorkerComponentName,
		Image:            image,
		Command:          command,
		Args:             []string{rayStartCommand(cluster, node, role)},
		Env:              env,
		DockerRunOptions: dockerRunOptions,
		HealthCheck: &v1.NodeComponentHealthCheck{
			Port: v1.RayletMetricsPort,
		},
	}
}

func rayRuntimeEnv(profile *v1.AcceleratorProfile, rotateLogs bool) map[string]string {
	env := map[string]string{
		"RAY_DEFAULT_OBJECT_STORE_MEMORY_PROPORTION": "0.1",
		"DOCKER_CONFIG":                                  rayDockerConfigMountDir,
		"RAY_enable_open_telemetry":                      "false",
		"RAY_EXPERIMENTAL_RUNTIME_ENV_CONTAINER_RUNTIME": "docker",
		"RAY_process_group_cleanup_enabled":              "true",
	}

	if rotateLogs {
		env["RAY_ROTATION_MAX_BYTES"] = "104857600"
		env["RAY_ROTATION_BACKUP_COUNT"] = "2"
	}

	if profile == nil || profile.ClusterRuntime == nil {
		return env
	}

	for key, value := range profile.ClusterRuntime.Env {
		env[key] = value
	}

	return env
}

func rayRuntimeDockerRunOptions(profile *v1.AcceleratorProfile) []string {
	options := []string{
		"--net=host",
		"--ulimit nofile=65536:65536",
		"--volume /var/run/docker.sock:/var/run/docker.sock",
		"--volume " + rayDockerConfigHostDir + ":" + rayDockerConfigMountDir + ":ro",
		"--volume /tmp:/tmp",
		"--pid=host",
		"--ipc=host",
	}

	if profile == nil || profile.ClusterRuntime == nil {
		return options
	}

	if profile.ClusterRuntime.Runtime != "" {
		options = append(options, "--runtime="+profile.ClusterRuntime.Runtime)
	}

	options = append(options, profile.ClusterRuntime.Options...)

	return options
}

func clusterRuntimeImageSuffix(profile *v1.AcceleratorProfile) string {
	if profile == nil || profile.ClusterRuntime == nil {
		return ""
	}

	return profile.ClusterRuntime.ImageSuffix
}

func rayStartCommand(
	cluster *v1.StaticNodeCluster,
	node *v1.StaticNode,
	role v1.StaticNodeRole,
) string {
	parts := []string{
		"ray stop",
		"ulimit -n 65536",
	}

	commonArgs := strings.Join([]string{
		"--disable-usage-stats",
		"--node-manager-port=8077",
		"--dashboard-agent-listen-port=52365",
		"--min-worker-port=10002",
		"--max-worker-port=20000",
		"--runtime-env-agent-port=56999",
		fmt.Sprintf("--metrics-export-port=%d", v1.RayletMetricsPort),
	}, " ")

	// Ray otherwise auto-detects the node IP from the default route, which on a
	// multi-homed node can differ from the spec IP that cluster verification expects.
	// Older runtimes must keep their existing command during a control-plane upgrade.
	if supportsRayNodeIPAddress(cluster) && node != nil && node.Spec != nil && node.Spec.IP != "" {
		commonArgs += " --node-ip-address=" + node.Spec.IP
	}

	if role == v1.StaticNodeRoleHead {
		parts = append(parts, strings.Join([]string{
			"python /home/ray/start.py --head --port=6379 --dashboard-host=0.0.0.0",
			commonArgs,
			fmt.Sprintf("--dashboard-port=%d", v1.RayDashboardPort),
			"--ray-client-server-port=10001",
			"--block",
			rayNodeLabelArg(cluster, role),
		}, " "))
	} else {
		parts = append(parts, strings.Join([]string{
			"python /home/ray/start.py --address=" + staticNodeClusterHeadIP(cluster) + ":6379",
			commonArgs,
			"--block",
			rayNodeLabelArg(cluster, role),
		}, " "))
	}

	return strings.Join(parts, " && ")
}

func supportsRayNodeIPAddress(cluster *v1.StaticNodeCluster) bool {
	if cluster == nil || cluster.Spec == nil {
		return false
	}

	supported, err := clusterversion.SupportsRayNodeIPAddress(cluster.Spec.Version)

	return err == nil && supported
}

func rayNodeLabelArg(cluster *v1.StaticNodeCluster, role v1.StaticNodeRole) string {
	labels := rayNodeLabels(cluster, role)

	content, err := json.Marshal(labels)
	if err != nil || len(labels) == 0 {
		return ""
	}

	return "--labels='" + string(content) + "'"
}

func rayNodeLabels(cluster *v1.StaticNodeCluster, role v1.StaticNodeRole) map[string]string {
	labels := map[string]string{}
	if cluster != nil && cluster.Spec != nil && cluster.Spec.Version != "" {
		labels[v1.NeutreeServingVersionLabel] = cluster.Spec.Version
	}

	if role == v1.StaticNodeRoleWorker {
		labels[v1.NeutreeNodeProvisionTypeLabel] = v1.StaticNodeProvisionType
	}

	return labels
}

func staticNodeClusterHeadIP(cluster *v1.StaticNodeCluster) string {
	if cluster == nil || cluster.Spec == nil {
		return ""
	}

	for _, node := range cluster.Spec.Nodes {
		if normalizeStaticNodeRole(node.Role) == v1.StaticNodeRoleHead {
			return node.IP
		}
	}

	return ""
}

func buildNodeWarmSpec(components []v1.NodeComponentSpec) *v1.WarmSpec {
	if len(components) == 0 {
		return nil
	}

	images := make([]v1.WarmImageSpec, 0, len(components))
	seen := map[string]struct{}{}

	for _, component := range components {
		if component.Image == "" {
			continue
		}

		if _, exists := seen[component.Image]; exists {
			continue
		}

		seen[component.Image] = struct{}{}

		images = append(images, v1.WarmImageSpec{
			Name:     warmImageName(component),
			Ref:      component.Image,
			Required: true,
		})
	}

	if len(images) == 0 {
		return nil
	}

	return &v1.WarmSpec{
		Images: images,
	}
}

func buildRayRuntimeImage(cluster *v1.StaticNodeCluster, imageSuffixes ...string) string {
	if cluster == nil || cluster.Spec == nil || cluster.Spec.Version == "" || cluster.Spec.ImageRegistry == "" {
		return ""
	}

	imageSuffix := ""
	if len(imageSuffixes) > 0 {
		imageSuffix = imageSuffixes[0]
	}

	return util.BuildClusterImageRef(strings.TrimRight(cluster.Spec.ImageRegistry, "/"), cluster.Spec.Version, imageSuffix)
}

func warmImageName(component v1.NodeComponentSpec) string {
	if isRayComponentName(component.Name) {
		return rayRuntimeWarmImageName
	}

	return component.Name
}
