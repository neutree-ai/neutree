package orchestrator

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/url"
	"path"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator"
	"github.com/neutree-ai/neutree/internal/constants"
	"github.com/neutree-ai/neutree/internal/util"
	accpkg "github.com/neutree-ai/neutree/pkg/accelerator"
)

const (
	// defaultStartupTimeoutSeconds is the K8s startup window for an endpoint
	// when deployment_options.startup_timeout_seconds is unset. Matches the
	// historical hard-coded progressDeadlineSeconds (1200s = 20 min).
	defaultStartupTimeoutSeconds = 1200
	// startupProbePeriodSeconds is the startupProbe periodSeconds used by the
	// engine K8s templates. failureThreshold = timeout / periodSeconds.
	startupProbePeriodSeconds = 10
)

// startupTimeoutSecondsKey is the deployment_options key carrying the
// per-endpoint K8s startup window.
const startupTimeoutSecondsKey = "startup_timeout_seconds"

type DeploymentManifestVariables struct {
	EndpointName    string
	Namespace       string
	ClusterName     string
	Workspace       string
	EngineName      string
	EngineVersion   string
	ImagePrefix     string
	ImageRepo       string
	ImageTag        string
	ImagePullSecret string
	ModelArgs       map[string]interface{}
	EngineArgs      map[string]interface{}
	Resources       map[string]string
	Env             map[string]string
	Annotations     map[string]string // Kept empty for stored templates that reference .Annotations.
	Volumes         []corev1.Volume
	VolumeMounts    []corev1.VolumeMount
	RoutingLogic    string
	Replicas        int32
	NodeSelector    map[string]string
	NeutreeVersion  string
	// ProgressDeadlineSeconds bounds how long the Deployment may take to
	// become available before the controller reports ProgressDeadlineExceeded.
	// StartupProbeFailureThreshold is the startupProbe failureThreshold; with
	// periodSeconds=10 it bounds how long the kubelet lets the engine start
	// before killing it. Both are derived from deployment_options
	// startup_timeout_seconds (default 1200s).
	ProgressDeadlineSeconds      int
	StartupProbeFailureThreshold int

	DeploymentAnnotations map[string]string
	// These fields are merged after rendering, not exposed to the YAML template.
	podTemplateAnnotations map[string]string
	placementNodeSelector  map[string]string
}

func buildDeploymentObjects(deployTemplate string, renderVars DeploymentManifestVariables) (*unstructured.UnstructuredList, error) {
	objects, err := util.RenderKubernetesManifest(deployTemplate, renderVars)
	if err != nil {
		return nil, err
	}

	if len(renderVars.placementNodeSelector) == 0 && len(renderVars.podTemplateAnnotations) == 0 {
		return objects, nil
	}

	// Apply compares the rendered spec before running its mutation callbacks.
	// Device-only changes must already be present in the desired Pod template.
	deployment, err := findEndpointDeployment(objects, renderVars.Namespace, renderVars.EndpointName)
	if err != nil {
		return nil, err
	}

	if err := mergePodTemplateFields(deployment, renderVars.placementNodeSelector, "spec", "nodeSelector"); err != nil {
		return nil, err
	}

	if err := mergePodTemplateFields(deployment, renderVars.podTemplateAnnotations, "metadata", "annotations"); err != nil {
		return nil, err
	}

	return objects, nil
}

func mergePodTemplateFields(deployment *unstructured.Unstructured, values map[string]string, section, field string) error {
	if len(values) == 0 {
		return nil
	}

	fields := []string{"spec", "template", section, field}

	raw, _, err := unstructured.NestedFieldNoCopy(deployment.Object, fields...)
	if err != nil {
		return errors.Wrapf(err, "read %s in deployment %s", field, deployment.GetName())
	}

	// A stored template with an empty range can render a null map.
	if raw == nil {
		return unstructured.SetNestedStringMap(deployment.Object, values, fields...)
	}

	existing, _, err := unstructured.NestedStringMap(deployment.Object, fields...)
	if err != nil {
		return errors.Wrapf(err, "read %s in deployment %s", field, deployment.GetName())
	}

	for key, value := range values {
		if current, found := existing[key]; found && current != value {
			return fmt.Errorf("pod template %s key %q conflicts with deployment %s", field, key, deployment.GetName())
		}

		existing[key] = value
	}

	return unstructured.SetNestedStringMap(deployment.Object, existing, fields...)
}

// setBasicVariables initializes the basic deployment variables
func (k *kubernetesOrchestrator) setBasicVariables(data *DeploymentManifestVariables, endpoint *v1.Endpoint, deployedCluster *v1.Cluster, engine *v1.Engine) {
	data.EndpointName = endpoint.Metadata.Name
	data.Namespace = util.ClusterNamespace(deployedCluster)
	data.ClusterName = deployedCluster.Metadata.Name
	data.Workspace = deployedCluster.Metadata.Workspace
	data.EngineName = engine.Metadata.Name
	data.EngineVersion = endpoint.Spec.Engine.Version
	data.ImagePullSecret = constants.ImagePullSecretName
	data.Replicas = int32(*endpoint.Spec.Replicas.Num)
	data.RoutingLogic = "roundrobin"
	data.NeutreeVersion = deployedCluster.Spec.Version
}

// setDeployImageVariables sets the container image repository and tag for deployment
func (k *kubernetesOrchestrator) setDeployImageVariables(data *DeploymentManifestVariables,
	endpoint *v1.Endpoint, engine *v1.Engine, imageRegistry *v1.ImageRegistry) error {
	imagePrefix, err := util.GetImagePrefix(imageRegistry)
	if err != nil {
		return errors.Wrapf(err, "failed to get image prefix for image registry %s", imageRegistry.Metadata.WorkspaceName())
	}

	data.ImagePrefix = imagePrefix

	acceleratorType := endpoint.Spec.Resources.GetAcceleratorType()

	imageName, imageTag, err := k.getImageForAccelerator(engine, endpoint.Spec.Engine.Version, acceleratorType)
	if err != nil {
		return errors.Wrapf(err, "failed to get image for accelerator %s", acceleratorType)
	}

	data.ImageRepo = imageName
	data.ImageTag = imageTag

	return nil
}

// setRoutingLogic sets the routing logic from deployment options
func (k *kubernetesOrchestrator) setRoutingLogic(data *DeploymentManifestVariables, endpoint *v1.Endpoint) {
	if endpoint.Spec.DeploymentOptions != nil && endpoint.Spec.DeploymentOptions["scheduler"] != nil {
		scheduleConfig, ok := endpoint.Spec.DeploymentOptions["scheduler"].(map[string]interface{})
		if ok {
			if logic, exists := scheduleConfig["type"].(string); exists {
				data.RoutingLogic = logic
			}
		}
	}
}

// setEngineDefaultArgs sets default arguments for specific engines
func (k *kubernetesOrchestrator) setEngineDefaultArgs(data *DeploymentManifestVariables, engine *v1.Engine) {
	switch engine.Metadata.Name { //nolint:gocritic
	case v1.EngineNameLlamaCpp:
		if _, exists := data.EngineArgs["interrupt_requests"]; !exists {
			data.EngineArgs["interrupt_requests"] = "false"
		}
	}
}

// setEngineTensorParallelDefault auto-sets the engine's tensor-parallel-size
// arg = GPU count when GPU > 1 and is a whole number. Must be called after
// user engine_args are merged, because users may provide the key in either
// hyphen or underscore format. The K8s template applies sprig
// `replace "_" "-"` at render time so both forms map to the same CLI flag.
func setEngineTensorParallelDefault(data *DeploymentManifestVariables, endpoint *v1.Endpoint, engine *v1.Engine) {
	if endpoint.Spec.Resources == nil {
		return
	}

	tpKey := engineTPArgKey(engine.Metadata.Name)
	if tpKey == "" {
		return
	}

	gpuCount := endpoint.Spec.Resources.GetGPUCount()
	if gpuCount <= 1 || math.Trunc(gpuCount) != gpuCount {
		return
	}

	dashKey := strings.ReplaceAll(tpKey, "_", "-")
	_, hasDash := data.EngineArgs[dashKey]
	_, hasUnderscore := data.EngineArgs[tpKey]

	if !hasDash && !hasUnderscore {
		data.EngineArgs[tpKey] = int(gpuCount)
	}
}

// setEngineArgs sets engine arguments from endpoint variables
func (k *kubernetesOrchestrator) setEngineArgs(data *DeploymentManifestVariables, endpoint *v1.Endpoint, engine *v1.Engine) error {
	// Set engine-specific default arguments first
	k.setEngineDefaultArgs(data, engine)

	// Then apply user-provided arguments (can override defaults)
	if endpoint.Spec.Variables != nil {
		if v, ok := endpoint.Spec.Variables["engine_args"].(map[string]interface{}); ok {
			maps.Copy(data.EngineArgs, v)
		}
	}

	version := findEngineVersion(engine, data.EngineVersion)
	if err := setEngineObservabilityArgs(data.EngineArgs, engine.Metadata.Name, v1.KubernetesClusterType, version); err != nil {
		return err
	}

	// Auto-set tensor-parallel-size after user args are merged, so we can
	// detect user-provided values in either key format. Applies to engines
	// that expose a TP arg (vLLM / SGLang).
	setEngineTensorParallelDefault(data, endpoint, engine)

	if engine.Metadata.Name == v1.EngineNameVLLM {
		if err := normalizeVLLMEngineArgs(data.EngineArgs); err != nil {
			return err
		}
	}

	// Prepare engine arg values for YAML double-quoted template rendering.
	// Handles native maps, unescaped JSON strings, and pre-escaped strings.
	prepareEngineArgsForTemplate(data.EngineArgs, engine.Metadata.Name)

	return nil
}

func prepareEngineArgsForTemplate(args map[string]interface{}, engineName string) {
	if engineName != v1.EngineNameVLLM {
		escapeEngineArgsForTemplate(args)
		return
	}

	for k, v := range args {
		if list, ok := toInterfaceSlice(v); ok {
			args[k] = list
			continue
		}

		if val, ok := v.(string); ok {
			var parsed interface{}
			if err := json.Unmarshal([]byte(val), &parsed); err == nil {
				if list, ok := toInterfaceSlice(parsed); ok {
					args[k] = list
					continue
				}
			}
		}

		args[k] = prepareEngineArgValueForDoubleQuote(v)
	}
}

func prepareEngineArgValueForDoubleQuote(v interface{}) interface{} {
	switch val := v.(type) {
	case float64:
		// Numbers decoded into map[string]interface{} become float64. Preserve
		// integer-valued engine arguments as decimal strings because Go's default
		// template formatting can emit large floats in scientific notation, which
		// integer CLI parsers reject.
		if !math.IsNaN(val) && !math.IsInf(val, 0) && math.Trunc(val) == val {
			return strconv.FormatFloat(val, 'f', -1, 64)
		}
	case map[string]interface{}, []interface{}:
		b, err := json.Marshal(v)
		if err == nil {
			return escapeForYAMLDoubleQuote(string(b))
		}
	case string:
		var parsed interface{}
		if err := json.Unmarshal([]byte(val), &parsed); err == nil {
			switch parsed.(type) {
			case map[string]interface{}, []interface{}:
				return escapeForYAMLDoubleQuote(val)
			}
		}
	default:
		if list, ok := toInterfaceSlice(val); ok {
			b, err := json.Marshal(list)
			if err == nil {
				return escapeForYAMLDoubleQuote(string(b))
			}
		}
	}

	return v
}

func toInterfaceSlice(v interface{}) ([]interface{}, bool) {
	if s, ok := v.([]interface{}); ok {
		return s, true
	}

	rv := reflect.ValueOf(v)
	if !rv.IsValid() || (rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array) {
		return nil, false
	}

	if rv.Type().Elem().Kind() == reflect.Uint8 {
		return nil, false
	}

	out := make([]interface{}, rv.Len())
	for i := 0; i < rv.Len(); i++ {
		out[i] = rv.Index(i).Interface()
	}

	return out, true
}

// escapeEngineArgsForTemplate prepares engine arg values for use in YAML
// double-quoted template contexts (e.g. "{{ $value }}"). It handles:
//   - Native map/slice: serialized to JSON, then YAML-escaped
//   - Unescaped JSON string '{"method":"mtp"}': YAML-escaped so inner quotes
//     don't break the YAML double-quoted scalar
//   - Pre-escaped string '{\"method\":\"mtp\"}': left as-is (already YAML-safe,
//     json.Unmarshal fails on the backslashes)
//   - Integer-valued float64: formatted as decimal string to avoid scientific notation
//   - Simple string "float16", non-integer float64: left as-is
func escapeEngineArgsForTemplate(args map[string]interface{}) {
	for k, v := range args {
		args[k] = prepareEngineArgValueForDoubleQuote(v)
	}
}

// escapeForYAMLDoubleQuote escapes a string for use inside a YAML double-quoted
// scalar. Backslashes must be escaped first to avoid double-escaping quotes.
func escapeForYAMLDoubleQuote(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)

	return s
}

// setResourceVariables sets resource specifications and node selector
func (k *kubernetesOrchestrator) setResourceVariables(data *DeploymentManifestVariables, endpoint *v1.Endpoint, deployedCluster *v1.Cluster) error {
	resourceSpec, err := accelerator.ConvertToKubernetes(k.acceleratorMgr, accpkg.ConvertInput{
		Cluster:   deployedCluster,
		Endpoint:  endpoint,
		Spec:      endpoint.Spec.Resources,
		Placement: endpoint.Spec.Placement,
	})
	if err != nil {
		return errors.Wrapf(err, "failed to convert resources for endpoint %s", endpoint.Metadata.Name)
	}

	if resourceSpec == nil {
		return nil
	}

	if resourceSpec.Requests != nil {
		maps.Copy(data.Resources, resourceSpec.Requests)
	}

	data.DeploymentAnnotations = resourceSpec.DeploymentAnnotations
	data.podTemplateAnnotations = resourceSpec.PodTemplateAnnotations

	// Legacy templates can interpret unquoted selectors as YAML numbers or booleans.
	// With placement, merge both sources as strings after rendering instead.
	if placement := endpoint.Spec.Placement; !placement.IsZero() {
		data.placementNodeSelector = resourceSpec.NodeSelector
		for key, value := range placement.NodeSelector {
			if required, exists := data.placementNodeSelector[key]; exists && required != value {
				return fmt.Errorf("node selector %q conflicts with accelerator requirements", key)
			}

			data.placementNodeSelector[key] = value
		}
	} else {
		data.NodeSelector = resourceSpec.NodeSelector
	}

	if resourceSpec.Env != nil {
		maps.Copy(data.Env, resourceSpec.Env)
	}

	return nil
}

// setEnvironmentVariables initializes environment variables from endpoint spec
func (k *kubernetesOrchestrator) setEnvironmentVariables(data *DeploymentManifestVariables, endpoint *v1.Endpoint) {
	if endpoint.Spec.Env != nil {
		maps.Copy(data.Env, endpoint.Spec.Env)
	}
}

// setModelCacheVariables configures model cache volumes and environment variables
func (k *kubernetesOrchestrator) setModelCacheVariables(data *DeploymentManifestVariables, deployedCluster *v1.Cluster) error {
	modelCaches, err := util.GetClusterModelCache(*deployedCluster)
	if err != nil {
		return errors.Wrapf(err, "failed to get model cache for cluster %s", deployedCluster.Metadata.Name)
	}

	volumes, volumeMounts, modelEnv := generateModelCacheConfig(modelCaches)
	if len(volumes) > 0 {
		data.Volumes = append(data.Volumes, volumes...)
	}

	if len(volumeMounts) > 0 {
		data.VolumeMounts = append(data.VolumeMounts, volumeMounts...)
	}

	if modelEnv != nil {
		maps.Copy(data.Env, modelEnv)
	}

	return nil
}

// setModelArgs initializes model arguments from endpoint spec.
//
// endpoint.Spec.Model is nil for an engine that ships its own model (e.g.
// Flex): there is nothing to place, so ModelArgs stays empty rather than
// dereferencing a spec field the endpoint never had.
func (k *kubernetesOrchestrator) setModelArgs(data *DeploymentManifestVariables, endpoint *v1.Endpoint, modelRegistry *v1.ModelRegistry) {
	if endpoint.Spec.Model == nil {
		return
	}

	modelArgs := map[string]interface{}{
		"name":          endpoint.Spec.Model.Name,
		"version":       endpoint.Spec.Model.Version,
		"file":          endpoint.Spec.Model.File,
		"task":          endpoint.Spec.Model.Task,
		"path":          endpoint.Spec.Model.Name, // default to model name
		"registry_type": endpointModelRegistryType(modelRegistry),
	}

	modelArgs["serve_name"] = endpointModelServeName(endpoint, modelRegistry)

	maps.Copy(data.ModelArgs, modelArgs)
}

// setModelRegistryVariables adapts model registry specific settings
func (k *kubernetesOrchestrator) setModelRegistryVariables(data *DeploymentManifestVariables, endpoint *v1.Endpoint,
	deployedCluster *v1.Cluster, modelRegistry *v1.ModelRegistry) error {
	modelCacheRelativePath := v1.DefaultModelCacheRelativePath

	modelCaches, err := util.GetClusterModelCache(*deployedCluster)
	if err != nil {
		return errors.Wrapf(err, "failed to get model caches")
	}

	// TODO: Now we only use the first model cache for simplicity, In the future, we may support specific model cache.
	if len(modelCaches) > 0 {
		modelCacheRelativePath = modelCaches[0].Name
	}

	// With no registry there is nothing to place from: the model args keep the
	// bare name / version the spec carries.
	switch endpointModelRegistryType(modelRegistry) {
	case string(v1.BentoMLModelRegistryType):
		url, _ := url.Parse(modelRegistry.Spec.Url) // nolint: errcheck
		if url != nil && url.Scheme == v1.BentoMLModelRegistryConnectTypeNFS {
			modelRealVersion, err := getDeployedModelRealVersion(modelRegistry, endpoint.Spec.Model.Name, endpoint.Spec.Model.Version)
			if err != nil {
				return errors.Wrapf(err, "failed to get deployed model real version for model %s", endpoint.Spec.Model.Name)
			}

			data.ModelArgs["version"] = modelRealVersion
			mountPath := filepath.Join("/mnt", "bentoml")
			// bentoml model registry path: <BENTOML_HOME>/models/<model_name>/<model_version>
			// so we need to append "models" to the path
			data.ModelArgs["registry_path"] = filepath.Join(mountPath, "models", endpoint.Spec.Model.Name, modelRealVersion)
			data.ModelArgs["path"] = filepath.Join(v1.DefaultK8sClusterModelCacheMountPath, modelCacheRelativePath, endpoint.Spec.Model.Name, modelRealVersion)

			data.Volumes = append(data.Volumes, corev1.Volume{
				Name: "bentoml-model-registry",
				VolumeSource: corev1.VolumeSource{
					NFS: &corev1.NFSVolumeSource{
						Server: url.Hostname(),
						Path:   url.Path,
					},
				},
			})

			data.VolumeMounts = append(data.VolumeMounts, corev1.VolumeMount{
				Name:      "bentoml-model-registry",
				MountPath: mountPath,
			})
		}

	case string(v1.HuggingFaceModelRegistryType):
		data.Env[v1.HFEndpoint] = strings.TrimSuffix(modelRegistry.Spec.Url, "/")
		if modelRegistry.Spec.Credentials != "" {
			data.Env[v1.HFTokenEnv] = modelRegistry.Spec.Credentials
		}

		modelRealVersion, err := getDeployedModelRealVersion(modelRegistry, endpoint.Spec.Model.Name, endpoint.Spec.Model.Version)
		if err != nil {
			return errors.Wrapf(err, "failed to get deployed model real version for model %s", endpoint.Spec.Model.Name)
		}

		data.ModelArgs["version"] = modelRealVersion
		data.ModelArgs["registry_path"] = endpoint.Spec.Model.Name
		data.ModelArgs["path"] = filepath.Join(v1.DefaultK8sClusterModelCacheMountPath, modelCacheRelativePath, endpoint.Spec.Model.Name, modelRealVersion)

	case v1.ModelScopeModelRegistryType:
		data.Env[v1.ModelScopeEndpointEnv] = strings.TrimSuffix(modelRegistry.Spec.Url, "/")
		if modelRegistry.Spec.Credentials != "" {
			data.Env[v1.ModelScopeTokenEnv] = modelRegistry.Spec.Credentials
		}

		modelRealVersion, err := getDeployedModelRealVersion(modelRegistry, endpoint.Spec.Model.Name, endpoint.Spec.Model.Version)
		if err != nil {
			return errors.Wrapf(err, "failed to get deployed model real version for model %s", endpoint.Spec.Model.Name)
		}

		data.ModelArgs["version"] = modelRealVersion
		data.ModelArgs["registry_path"] = endpoint.Spec.Model.Name
		data.ModelArgs["path"] = filepath.Join(v1.DefaultK8sClusterModelCacheMountPath, modelCacheRelativePath, endpoint.Spec.Model.Name, modelRealVersion)
	}

	return nil
}

// addSharedMemoryVolume adds shared memory volume to the deployment
func (k *kubernetesOrchestrator) addSharedMemoryVolume(data *DeploymentManifestVariables) {
	data.Volumes = append(data.Volumes, corev1.Volume{
		Name: "dshm",
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{
				// none size limit mean the sharing memory size equals node allocated memory.
				Medium: corev1.StorageMediumMemory,
			},
		},
	})

	data.VolumeMounts = append(data.VolumeMounts, corev1.VolumeMount{
		Name:      "dshm",
		MountPath: "/dev/shm",
	})
}

func (k *kubernetesOrchestrator) buildManifestVariables(endpoint *v1.Endpoint, deployedCluster *v1.Cluster, modelRegistry *v1.ModelRegistry,
	engine *v1.Engine, imageRegistry *v1.ImageRegistry) (DeploymentManifestVariables, error) {
	// Initialize deployment manifest variables
	data := newDeploymentManifestVariables()

	// Set basic variables
	k.setBasicVariables(&data, endpoint, deployedCluster, engine)

	// Set startup timeout (progressDeadlineSeconds + startupProbe threshold)
	if err := k.setStartupTimeoutVariables(&data, endpoint); err != nil {
		return DeploymentManifestVariables{}, err
	}

	// Set deploy image variables
	if err := k.setDeployImageVariables(&data, endpoint, engine, imageRegistry); err != nil {
		return DeploymentManifestVariables{}, err
	}

	// Set routing logic
	k.setRoutingLogic(&data, endpoint)

	// Set engine args
	if err := k.setEngineArgs(&data, endpoint, engine); err != nil {
		return DeploymentManifestVariables{}, err
	}

	// Set resource variables
	if err := k.setResourceVariables(&data, endpoint, deployedCluster); err != nil {
		return DeploymentManifestVariables{}, err
	}

	// Set environment variables
	k.setEnvironmentVariables(&data, endpoint)

	// Set model cache variables
	if err := k.setModelCacheVariables(&data, deployedCluster); err != nil {
		return DeploymentManifestVariables{}, err
	}

	// Set model args
	k.setModelArgs(&data, endpoint, modelRegistry)

	// Set model registry specific variables
	if err := k.setModelRegistryVariables(&data, endpoint, deployedCluster, modelRegistry); err != nil {
		return DeploymentManifestVariables{}, err
	}

	// Add shared memory volume
	k.addSharedMemoryVolume(&data)

	return data, nil
}

func (k *kubernetesOrchestrator) getDeployTemplate(endpoint *v1.Endpoint, engine *v1.Engine) (string, error) {
	mode := "default"

	if endpoint.Spec.DeploymentOptions != nil && endpoint.Spec.DeploymentOptions["deploy_mode"] != nil {
		deployMode, ok := endpoint.Spec.DeploymentOptions["deploy_mode"].(string)
		if ok {
			mode = deployMode
		}
	}

	for _, version := range engine.Spec.Versions {
		if version.Version == endpoint.Spec.Engine.Version {
			// Use the new GetDeployTemplate method which handles Base64 decoding automatically
			template, err := version.GetDeployTemplate("kubernetes", mode)
			if err != nil {
				return "", errors.Wrapf(err, "failed to get deployment template for endpoint %s", endpoint.Metadata.WorkspaceName())
			}

			return template, nil
		}
	}

	return "", errors.Errorf("engine version %s not found for endpoint %s", endpoint.Spec.Engine.Version, endpoint.Metadata.WorkspaceName())
}

// getImageForAccelerator retrieves the appropriate container image for a specific accelerator type
// from the engine version specification. It returns the full image name and tag.
//
// Parameters:
//   - engine: The engine object containing version specifications
//   - version: The specific engine version to use
//   - acceleratorType: The accelerator type (e.g., "nvidia-gpu", "amd-gpu", "cpu")
//   - imagePrefix: The image registry prefix (e.g., "registry.neutree.ai/neutree")
//
// Returns:
//   - imageName: The full image name with registry prefix (e.g., "registry.neutree.ai/neutree/vllm")
//   - imageTag: The image tag (e.g., "v0.5.0")
//   - error: Any error encountered during image selection
func (k *kubernetesOrchestrator) getImageForAccelerator(engine *v1.Engine, version string, acceleratorType string) (string, string, error) {
	targetVersion := findEngineVersion(engine, version)
	if targetVersion == nil {
		return "", "", errors.Errorf("engine version %s not found in engine %s", version, engine.Metadata.Name)
	}

	// Check if the engine version has images configured
	if len(targetVersion.Images) == 0 {
		// Fallback to legacy behavior: use cluster image name convention
		imageName := engine.Metadata.Name
		return imageName, version, nil
	}

	// Default to "cpu" if no accelerator type is specified
	if acceleratorType == "" {
		acceleratorType = acceleratorTypeCPU
	}

	// Get image for the specific accelerator type
	engineImage := targetVersion.GetImageForK8sAccelerator(acceleratorType)
	if engineImage == nil {
		supportedAccelerators := targetVersion.GetSupportedAccelerators()

		return "", "", errors.Errorf(
			"no kubernetes image for accelerator %q in engine %s version %s; declare a default or k8s_<accel> key. Supported accelerators: %v",
			acceleratorType, engine.Metadata.Name, version, supportedAccelerators,
		)
	}

	imageName, imageTag := engineImage.GetFullImagePath()
	if imageTag == "" {
		imageTag = version // Fallback to engine version if tag is not specified
	}

	return imageName, imageTag, nil
}

func generateModelCacheConfig(modelCaches []v1.ModelCache) ([]corev1.Volume, []corev1.VolumeMount, map[string]string) {
	volumes := []corev1.Volume{}
	volumeMounts := []corev1.VolumeMount{}
	env := make(map[string]string)

	volumes = append(volumes, corev1.Volume{
		Name: "models-cache-tmp",
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{
				Medium: corev1.StorageMediumDefault,
			},
		},
	})

	volumeMounts = append(volumeMounts, corev1.VolumeMount{
		Name:      "models-cache-tmp",
		MountPath: v1.DefaultK8sClusterModelCacheMountPath,
	})

	for _, cache := range modelCaches {
		name := util.CacheName(cache)
		if cache.HostPath != nil {
			volumes = append(volumes, corev1.Volume{
				Name: name,
				VolumeSource: corev1.VolumeSource{
					HostPath: &corev1.HostPathVolumeSource{
						Path: cache.HostPath.Path,
					},
				},
			})

			volumeMounts = append(volumeMounts, corev1.VolumeMount{
				Name:      name,
				MountPath: path.Join(v1.DefaultK8sClusterModelCacheMountPath, cache.Name),
			})
		}

		if cache.NFS != nil {
			volumes = append(volumes, corev1.Volume{
				Name: name,
				VolumeSource: corev1.VolumeSource{
					NFS: &corev1.NFSVolumeSource{
						Server: cache.NFS.Server,
						Path:   cache.NFS.Path,
					},
				},
			})

			volumeMounts = append(volumeMounts, corev1.VolumeMount{
				Name:      name,
				MountPath: path.Join(v1.DefaultK8sClusterModelCacheMountPath, cache.Name),
			})
		}

		if cache.PVC != nil {
			volumes = append(volumes, corev1.Volume{
				Name: name,
				VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
						ClaimName: name,
					},
				},
			})

			volumeMounts = append(volumeMounts, corev1.VolumeMount{
				Name:      name,
				MountPath: path.Join(v1.DefaultK8sClusterModelCacheMountPath, cache.Name),
			})
		}
	}

	return volumes, volumeMounts, env
}

func newDeploymentManifestVariables() DeploymentManifestVariables {
	return DeploymentManifestVariables{
		Resources:                    make(map[string]string),
		Env:                          make(map[string]string),
		ModelArgs:                    make(map[string]interface{}),
		EngineArgs:                   make(map[string]interface{}),
		Volumes:                      []corev1.Volume{},
		VolumeMounts:                 []corev1.VolumeMount{},
		ProgressDeadlineSeconds:      defaultStartupTimeoutSeconds,
		StartupProbeFailureThreshold: defaultStartupTimeoutSeconds / startupProbePeriodSeconds,
	}
}

// resolveStartupTimeoutSeconds reads deployment_options.startup_timeout_seconds
// and returns the K8s startup window in seconds. Only a positive integer or a
// string that parses to a positive integer is accepted; anything else
// (non-numeric, zero, negative, sub-second fractional) is an error so the user
// learns the value did not take effect instead of silently falling back.
// Unset uses defaultStartupTimeoutSeconds (1200) so the rendered manifest
// stays byte-identical to the historical hard-coded template. Kubernetes
// clusters only; the SSH/Ray path never reads this key.
func resolveStartupTimeoutSeconds(endpoint *v1.Endpoint) (int, error) {
	if endpoint.Spec.DeploymentOptions != nil {
		if raw, ok := endpoint.Spec.DeploymentOptions[startupTimeoutSecondsKey]; ok {
			v, err := strconv.Atoi(fmt.Sprintf("%v", raw))
			if err != nil || v <= 0 {
				return 0, errors.Errorf("endpoint %s deployment_options.startup_timeout_seconds must be a positive integer, got %v",
					endpoint.Metadata.WorkspaceName(), raw)
			}

			return v, nil
		}
	}

	return defaultStartupTimeoutSeconds, nil
}

// setStartupTimeoutVariables derives the Deployment progress deadline and
// startupProbe failure threshold from the resolved startup window. Kubernetes
// clusters only; the SSH/Ray path never calls this.
func (k *kubernetesOrchestrator) setStartupTimeoutVariables(data *DeploymentManifestVariables, endpoint *v1.Endpoint) error {
	timeout, err := resolveStartupTimeoutSeconds(endpoint)
	if err != nil {
		return err
	}

	data.ProgressDeadlineSeconds = timeout
	data.StartupProbeFailureThreshold = (timeout + startupProbePeriodSeconds - 1) / startupProbePeriodSeconds

	return nil
}
