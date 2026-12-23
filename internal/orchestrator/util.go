package orchestrator

import (
	"fmt"
	"maps"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/pkg/errors"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator"
	"github.com/neutree-ai/neutree/internal/accelerator/plugin"
	"github.com/neutree-ai/neutree/internal/model_registry"
	accpkg "github.com/neutree-ai/neutree/pkg/accelerator"
	"github.com/neutree-ai/neutree/pkg/storage"
)

const acceleratorTypeCPU = "cpu"

var vllmHumanReadableIntPattern = regexp.MustCompile(`^(\d+(?:\.\d+)?)([kKmMgGtT])$`)

func findEngineVersion(engine *v1.Engine, version string) *v1.EngineVersion {
	if engine == nil || engine.Spec == nil {
		return nil
	}

	for _, candidate := range engine.Spec.Versions {
		if candidate != nil && candidate.Version == version {
			return candidate
		}
	}

	return nil
}

func setEngineObservabilityArgs(args map[string]interface{}, engineName, clusterType string, version *v1.EngineVersion) error {
	const (
		metrics   = "enable_metrics"
		kvMetrics = "kv_cache_metrics"
		kvSample  = "kv_cache_metrics_sample"
	)

	var keys []string

	switch {
	case engineName == v1.EngineNameVLLM && version != nil:
		keys = []string{"enable_force_include_usage", "enable_prompt_tokens_details", kvMetrics, kvSample}
	case engineName == v1.EngineNameSGLang:
		keys = []string{metrics}
		if version != nil {
			keys = append(keys, "stream_response_default_include_usage", "enable_cache_report")
		}
	default:
		return nil
	}

	var properties map[string]interface{}
	if version != nil {
		properties, _ = version.ValuesSchema["properties"].(map[string]interface{})
	}

	schemaDefault := func(key string) interface{} {
		property, _ := properties[key].(map[string]interface{})
		return property["default"]
	}

	for _, key := range keys {
		dashKey := strings.ReplaceAll(key, "_", "-")
		value, hasKey := args[key]
		dashValue, hasDash := args[dashKey]

		if !hasKey && !hasDash {
			switch {
			case key == kvSample:
				sample, _ := schemaDefault(key).(float64)
				if schemaDefault(kvMetrics) == true && sample > 0 && sample <= 1 {
					args[key] = sample
				}
			case key == metrics || schemaDefault(key) == true:
				args[key] = true
			}

			continue
		}

		// Compare aliases as text so false and "false" agree. Reject conflicting
		// values before collapsing both spellings into a single argument.
		if hasDash && hasKey && fmt.Sprint(value) != fmt.Sprint(dashValue) {
			return errors.Errorf("conflicting %s engine arguments %s and %s", engineName, key, dashKey)
		}

		// Kubernetes can pass a lone hyphenated flag directly to the CLI.
		// Ray passes Python keyword arguments, which require underscore names.
		if clusterType == v1.KubernetesClusterType && !hasKey {
			continue
		}

		if !hasKey {
			value = dashValue
		}

		// Python treats the string "false" as truthy. Convert only boolean
		// flags and leave the numeric sampling rate to the engine.
		if clusterType == v1.SSHClusterType && key != kvSample && (value == "true" || value == "false") {
			value = value == "true"
		}

		delete(args, dashKey)

		args[key] = value
	}

	return nil
}

// normalizeVLLMEngineArgs converts vLLM's human-readable KV-cache size to the
// native integer expected by its Python API, canonicalizing the hyphenated CLI
// flag form to the underscore field name AsyncEngineArgs accepts. Callers must
// pass a runtime copy, not the map stored on the Endpoint, so the user's
// readable value is retained.
func normalizeVLLMEngineArgs(args map[string]interface{}) error {
	const (
		key     = "kv_cache_memory_bytes"
		dashKey = "kv-cache-memory-bytes"
	)

	value, hasUnderscore := args[key]
	dashValue, hasDash := args[dashKey]

	if !hasUnderscore && !hasDash {
		return nil
	}

	if hasUnderscore && hasDash {
		return errors.Errorf("conflicting vLLM engine arguments %s and %s", key, dashKey)
	}

	sourceKey := key
	if hasDash {
		sourceKey = dashKey
		value = dashValue
	}

	parsed, err := parseVLLMHumanReadableInt(value)
	if err != nil {
		return errors.Wrapf(err, "invalid vLLM engine argument %s", sourceKey)
	}

	delete(args, dashKey)
	args[key] = parsed

	return nil
}

func parseVLLMHumanReadableInt(value interface{}) (int64, error) {
	switch value := value.(type) {
	case int:
		if value < 0 {
			return 0, errors.Errorf("expected a non-negative integer, got %d", value)
		}

		return int64(value), nil
	case int64:
		if value < 0 {
			return 0, errors.Errorf("expected a non-negative integer, got %d", value)
		}

		return value, nil
	case float64:
		if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || math.Trunc(value) != value || value >= float64(uint64(1)<<63) {
			return 0, errors.Errorf("expected a non-negative integer, got %v", value)
		}

		return int64(value), nil
	case string:
		value = strings.TrimSpace(value)
		if plain, err := strconv.ParseInt(value, 10, 64); err == nil && plain >= 0 {
			return plain, nil
		}

		matches := vllmHumanReadableIntPattern.FindStringSubmatch(value)
		if matches == nil {
			return 0, errors.Errorf("expected integer bytes or a k/K/m/M/g/G/t/T suffix, got %q", value)
		}

		number, suffix := matches[1], matches[2]
		multipliers := map[string]int64{
			"k": 1_000, "m": 1_000_000, "g": 1_000_000_000, "t": 1_000_000_000_000,
			"K": 1 << 10, "M": 1 << 20, "G": 1 << 30, "T": 1 << 40,
		}
		multiplier := multipliers[suffix]

		if suffix == strings.ToUpper(suffix) {
			integer, err := strconv.ParseInt(number, 10, 64)
			if err != nil || integer > math.MaxInt64/multiplier {
				return 0, errors.Errorf("value %q is not a representable binary size", value)
			}

			return integer * multiplier, nil
		}

		decimal, err := strconv.ParseFloat(number, 64)
		if err != nil || decimal*float64(multiplier) >= float64(uint64(1)<<63) {
			return 0, errors.Errorf("value %q is not a representable decimal size", value)
		}

		return int64(decimal * float64(multiplier)), nil
	default:
		return 0, errors.Errorf("expected integer or string, got %T", value)
	}
}

// engineTPArgKey returns the underscore-form engine_args key the engine
// uses for tensor parallel size. vLLM uses `tensor_parallel_size`; SGLang's
// ServerArgs dataclass field is `tp_size`. Returns "" when the engine
// doesn't take a TP arg (e.g. llama-cpp single-process). Shared by both the
// Ray (SSH cluster) and Kubernetes orchestrators so the auto-TP rule is
// defined exactly once.
func engineTPArgKey(engineName string) string {
	switch engineName {
	case v1.EngineNameVLLM:
		return "tensor_parallel_size"
	case v1.EngineNameSGLang:
		return "tp_size"
	default:
		return ""
	}
}

// endpointModelServeName is the model id the endpoint answers to over the
// OpenAI-compatible API, empty when the endpoint names no model (an engine
// that ships its own, e.g. Flex).
//
// A version is appended only for registries where it names a distinct stored
// artifact — bentoml. On a hub the "version" is a git revision, so appending it
// would publish a model as "Qwen/Qwen2.5-0.5B-Instruct:master", which is not a
// name any client would ask for and differs from what the same model is called
// when deployed from Hugging Face. Both hub kinds are excluded for that reason.
func endpointModelServeName(endpoint *v1.Endpoint, modelRegistry *v1.ModelRegistry) string {
	if endpoint.Spec.Model == nil {
		return ""
	}

	serveName := endpoint.Spec.Model.Name
	if endpoint.Spec.Engine != nil && endpoint.Spec.Engine.Engine == v1.EngineNameSGLang {
		return serveName
	}

	// No registry means no registry-side version to disambiguate against, so the
	// bare model name is the served name.
	if modelRegistry == nil || modelRegistry.Spec == nil {
		return serveName
	}

	if endpoint.Spec.Model.Version != "" && endpoint.Spec.Model.Version != v1.LatestVersion &&
		modelRegistry.Spec.Type != v1.HuggingFaceModelRegistryType &&
		modelRegistry.Spec.Type != v1.ModelScopeModelRegistryType {
		serveName = endpoint.Spec.Model.Name + ":" + endpoint.Spec.Model.Version
	}

	return serveName
}

func getEndpointDeployCluster(s storage.Storage, endpoint *v1.Endpoint) (*v1.Cluster, error) { //nolint:unparam
	clusterFilter := []storage.Filter{
		{
			Column:   "metadata->name",
			Operator: "eq",
			Value:    fmt.Sprintf(`"%s"`, endpoint.Spec.Cluster),
		},
	}

	if endpoint.Metadata.Workspace != "" {
		clusterFilter = append(clusterFilter, storage.Filter{
			Column:   "metadata->workspace",
			Operator: "eq",
			Value:    fmt.Sprintf(`"%s"`, endpoint.Metadata.Workspace),
		})
	}

	clusterList, err := s.ListCluster(storage.ListOption{Filters: clusterFilter})
	if err != nil {
		return nil, errors.Wrap(err, "failed to list cluster")
	}

	if len(clusterList) == 0 {
		return nil, storage.ErrResourceNotFound
	}

	return &clusterList[0], nil
}

func getUsedEngine(s storage.Storage, endpoint *v1.Endpoint) (*v1.Engine, error) {
	engine, err := s.ListEngine(storage.ListOption{
		Filters: []storage.Filter{
			{
				Column:   "metadata->name",
				Operator: "eq",
				Value:    strconv.Quote(endpoint.Spec.Engine.Engine),
			},
			{
				Column:   "metadata->workspace",
				Operator: "eq",
				Value:    strconv.Quote(endpoint.Metadata.Workspace),
			},
		},
	})
	if err != nil {
		return nil, errors.Wrap(err, "failed to list engine")
	}

	if len(engine) == 0 {
		return nil, errors.New("engine " + endpoint.Spec.Engine.Engine + " not found")
	}

	versionMatched := false

	for _, v := range engine[0].Spec.Versions {
		if v.Version == endpoint.Spec.Engine.Version {
			versionMatched = true
			break
		}
	}

	if !versionMatched {
		return nil, errors.New("engine " + endpoint.Spec.Engine.Engine + " version " + endpoint.Spec.Engine.Version + " not found")
	}

	return &engine[0], nil
}

// endpointNamesModelRegistry reports whether the endpoint has a model
// registry to resolve at all. False for an engine that ships its own model
// (e.g. Flex), where Spec.Model may be nil or carry no registry.
func endpointNamesModelRegistry(endpoint *v1.Endpoint) bool {
	return endpoint.Spec != nil && endpoint.Spec.Model != nil && endpoint.Spec.Model.Registry != ""
}

// resolveEndpointModelRegistry returns the model registry an endpoint deploys
// from, or nil when it names none.
//
// nil is a legitimate state, not a lookup failure: an engine that ships its own
// weights has nothing to fetch. Callers must handle it.
func resolveEndpointModelRegistry(s storage.Storage, endpoint *v1.Endpoint) (*v1.ModelRegistry, error) {
	if !endpointNamesModelRegistry(endpoint) {
		return nil, nil
	}

	return getEndpointModelRegistry(s, endpoint)
}

// endpointModelRegistryType renders the registry type for the deploy template,
// empty when the endpoint names no registry. The templates branch on this value,
// so an absent registry has to read as "none" rather than crash the render.
func endpointModelRegistryType(modelRegistry *v1.ModelRegistry) string {
	if modelRegistry == nil || modelRegistry.Spec == nil {
		return ""
	}

	return string(modelRegistry.Spec.Type)
}

func getEndpointModelRegistry(s storage.Storage, endpoint *v1.Endpoint) (*v1.ModelRegistry, error) {
	modelRegistry, err := s.ListModelRegistry(storage.ListOption{
		Filters: []storage.Filter{
			{
				Column:   "metadata->name",
				Operator: "eq",
				Value:    strconv.Quote(endpoint.Spec.Model.Registry),
			},
			{
				Column:   "metadata->workspace",
				Operator: "eq",
				Value:    strconv.Quote(endpoint.Metadata.Workspace),
			},
		},
	})
	if err != nil {
		return nil, errors.Wrap(err, "failed to list model registry")
	}

	if len(modelRegistry) == 0 {
		return nil, storage.ErrResourceNotFound
	}

	return &modelRegistry[0], nil
}

func getUsedImageRegistries(cluster *v1.Cluster, s storage.Storage) (*v1.ImageRegistry, error) {
	imageRegistryFilter := []storage.Filter{
		{
			Column:   "metadata->name",
			Operator: "eq",
			Value:    fmt.Sprintf(`"%s"`, cluster.Spec.ImageRegistry),
		},
	}

	if cluster.Metadata.Workspace != "" {
		imageRegistryFilter = append(imageRegistryFilter, storage.Filter{
			Column:   "metadata->workspace",
			Operator: "eq",
			Value:    fmt.Sprintf(`"%s"`, cluster.Metadata.Workspace),
		})
	}

	imageRegistryList, err := s.ListImageRegistry(storage.ListOption{Filters: imageRegistryFilter})
	if err != nil {
		return nil, errors.Wrap(err, "failed to list image registry")
	}

	if len(imageRegistryList) == 0 {
		return nil, storage.ErrResourceNotFound
	}

	return &imageRegistryList[0], nil
}

func convertToRay(acceleratorMgr accelerator.Manager, input accpkg.ConvertInput) (*v1.RayResourceSpec, error) {
	spec := input.Spec
	if spec == nil {
		return nil, fmt.Errorf("resource spec cannot be nil")
	}

	result := &v1.RayResourceSpec{
		Resources: make(map[string]float64),
	}

	appendResource := []*v1.RayResourceSpec{}

	// Convert CPU and Memory first
	commonResult := convertCPUToRay(spec)
	appendResource = append(appendResource, commonResult)

	acceleratorType := spec.GetAcceleratorType()

	if acceleratorType == "" {
		klog.V(4).InfoS("No accelerator type specified, using CPU-only configuration")
	} else {
		klog.V(4).InfoS("Converting resource spec to Ray",
			"acceleratorType", acceleratorType,
			"gpu", spec.GPU,
			"cpu", spec.CPU,
			"memory", spec.Memory,
		)

		converter, ok := acceleratorMgr.GetConverter(acceleratorType)
		if !ok {
			err := fmt.Errorf("no converter found for accelerator type: %s", acceleratorType)
			klog.ErrorS(err, "Conversion failed",
				"acceleratorType", acceleratorType,
			)

			return nil, err
		}

		acceleratorResult, err := converter.ConvertToRay(input)
		if err != nil {
			klog.ErrorS(err, "Converter execution failed",
				"acceleratorType", acceleratorType,
				"spec", spec,
			)

			return nil, fmt.Errorf("conversion failed for %s: %w", acceleratorType, err)
		}

		appendResource = append(appendResource, acceleratorResult)
	}

	for _, res := range appendResource {
		if res == nil {
			continue
		}

		result.NumGPUs += res.NumGPUs
		result.NumCPUs += res.NumCPUs
		result.Memory += res.Memory

		if res.Resources != nil {
			maps.Copy(result.Resources, res.Resources)
		}
	}

	// Add custom resources
	for k, v := range spec.GetCustomResources() {
		// Try to convert to number
		if floatVal, err := strconv.ParseFloat(v, 64); err == nil {
			result.Resources[k] = floatVal
		} else {
			klog.Warningf("Failed to parse custom resource %s value %s to float: %v", k, v, err)
		}
	}

	klog.V(4).InfoS("Conversion successful",
		"acceleratorType", acceleratorType,
		"numGPUs", result.NumGPUs,
		"numCPUs", result.NumCPUs,
		"memory", result.Memory,
		"resources", result.Resources,
	)

	return result, nil
}

func convertToKubernetes(acceleratorMgr accelerator.Manager, input accpkg.ConvertInput) (*v1.KubernetesResourceSpec, error) {
	spec := input.Spec
	if spec == nil {
		return nil, fmt.Errorf("resource spec cannot be nil")
	}

	result := &v1.KubernetesResourceSpec{
		Requests:     make(map[string]string),
		Limits:       make(map[string]string),
		NodeSelector: make(map[string]string),
		Annotations:  make(map[string]string),
		Env:          make(map[string]string),
	}

	appendResource := []*v1.KubernetesResourceSpec{}

	// Convert CPU and Memory first
	commonResult := convertCPUToKubernetes(spec)
	appendResource = append(appendResource, commonResult)

	acceleratorType := spec.GetAcceleratorType()

	if acceleratorType == "" {
		klog.V(4).InfoS("No accelerator type specified, using CPU-only configuration")
	} else {
		klog.V(4).InfoS("Converting resource spec to Kubernetes",
			"acceleratorType", acceleratorType,
			"gpu", spec.GPU,
			"cpu", spec.CPU,
		)

		converter, ok := acceleratorMgr.GetConverter(acceleratorType)
		if !ok {
			err := fmt.Errorf("no converter found for accelerator type: %s", acceleratorType)
			klog.ErrorS(err, "Conversion failed",
				"acceleratorType", acceleratorType,
			)

			return nil, err
		}

		acceleratorResult, err := converter.ConvertToKubernetes(input)
		if err != nil {
			klog.ErrorS(err, "Converter execution failed",
				"acceleratorType", acceleratorType,
				"spec", spec,
			)

			return nil, fmt.Errorf("conversion failed for %s: %w", acceleratorType, err)
		}

		klog.V(4).InfoS("Conversion successful",
			"acceleratorType", acceleratorType,
			"requests", result.Requests,
		)

		appendResource = append(appendResource, acceleratorResult)
	}

	for _, res := range appendResource {
		if res == nil {
			continue
		}

		if res.Requests != nil {
			maps.Copy(result.Requests, res.Requests)
		}

		if res.Limits != nil {
			maps.Copy(result.Limits, res.Limits)
		}

		if res.NodeSelector != nil {
			maps.Copy(result.NodeSelector, res.NodeSelector)
		}

		if res.Annotations != nil {
			maps.Copy(result.Annotations, res.Annotations)
		}

		if res.Env != nil {
			maps.Copy(result.Env, res.Env)
		}
	}

	// Add custom resources
	for k, v := range spec.GetCustomResources() {
		result.Requests[k] = v
		result.Limits[k] = v
	}

	return result, nil
}

func convertCPUToRay(spec *v1.ResourceSpec) *v1.RayResourceSpec {
	res := &v1.RayResourceSpec{
		Resources: make(map[string]float64),
	}

	if spec.GetCPUCount() > 0 {
		res.NumCPUs = spec.GetCPUCount()
	}

	if spec.GetMemoryInGB() > 0 {
		res.Memory = spec.GetMemoryInGB() * plugin.BytesPerGiB
	}

	return res
}

func convertCPUToKubernetes(spec *v1.ResourceSpec) *v1.KubernetesResourceSpec {
	res := &v1.KubernetesResourceSpec{
		Requests:     make(map[string]string),
		Limits:       make(map[string]string),
		NodeSelector: make(map[string]string),
		Annotations:  make(map[string]string),
	}

	if spec.GetCPUCount() > 0 {
		cpuStr := fmt.Sprintf("%.0f", spec.GetCPUCount())
		res.Requests["cpu"] = cpuStr
		res.Limits["cpu"] = cpuStr
	}

	if spec.GetMemoryInGB() > 0 {
		memoryStr := fmt.Sprintf("%.0fGi", spec.GetMemoryInGB())
		res.Requests["memory"] = memoryStr
		res.Limits["memory"] = memoryStr
	}

	return res
}

func getDeployedModelRealVersion(modelRegistry *v1.ModelRegistry, modelName, modelVersion string) (string, error) {
	if modelRegistry == nil {
		return "", fmt.Errorf("model registry cannot be nil")
	}

	if modelRegistry.Spec == nil {
		return "", fmt.Errorf("model registry spec cannot be nil")
	}

	if modelRegistry.Spec.Type == v1.HuggingFaceModelRegistryType {
		// For HuggingFace, return the version as-is (including empty string).
		// Empty string will be converted to None by the Python downloader,
		// which causes huggingface_hub to use the repository's default branch (main/master/etc).
		return modelVersion, nil
	}

	if modelRegistry.Spec.Type == v1.ModelScopeModelRegistryType {
		// Same shape as Hugging Face — the "version" is a git revision, not a
		// stored artifact version, so there is nothing to look up.
		//
		// "latest" is normalised away rather than passed through. ModelScope's
		// default branch is "master", not "main", and a wrong revision is not
		// refused by the hub: it answers HTTP 200 with an empty file list. The
		// downloader therefore omits the Revision parameter entirely for the
		// default, letting the hub resolve the repository's own default branch,
		// and "" is how that intent is spelled. This matches modelScope.revision()
		// in internal/model_registry/model_scope.go.
		if modelVersion == v1.LatestVersion {
			return "", nil
		}

		return modelVersion, nil
	}

	if modelRegistry.Spec.Type == v1.BentoMLModelRegistryType {
		if modelVersion != "" && modelVersion != v1.LatestVersion {
			return modelVersion, nil
		}

		// Fetch latest actual model version from model registry
		registryManager, err := model_registry.NewModelRegistry(modelRegistry)
		if err != nil {
			return "", errors.Wrapf(err, "failed to create model registry manager for model registry %s", modelRegistry.Metadata.Name)
		}

		latestModelVersionInfo, err := registryManager.GetModelVersion(modelName, modelVersion)
		if err != nil {
			return "", errors.Wrapf(err, "failed to get latest model version for %s", modelName)
		}

		return latestModelVersionInfo.Name, nil
	}

	return "", fmt.Errorf("unsupported model registry type: %s", modelRegistry.Spec.Type)
}

func IsEndpointPaused(endpoint *v1.Endpoint) bool {
	if endpoint.Spec != nil && endpoint.Spec.Replicas.Num != nil && *endpoint.Spec.Replicas.Num == 0 {
		return true
	}

	return false
}

// dependencyNotReadyError marks a dependency that exists and is configured
// correctly but is not usable right now (a cluster being updated, a registry
// that lost its connection). Only these failures may leave an already-deployed
// endpoint running; a misconfiguration still fails the endpoint.
type dependencyNotReadyError struct {
	msg string
}

func (e *dependencyNotReadyError) Error() string {
	return e.msg
}

func dependencyNotReadyf(format string, args ...interface{}) error {
	return &dependencyNotReadyError{msg: fmt.Sprintf(format, args...)}
}

func isDependencyNotReady(err error) bool {
	var target *dependencyNotReadyError

	return errors.As(err, &target)
}
