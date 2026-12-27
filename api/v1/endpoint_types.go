package v1

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"

	"github.com/neutree-ai/neutree/pkg/scheme"
)

type ModelSpec struct {
	Registry string `json:"registry,omitempty"`
	Name     string `json:"name,omitempty"`
	File     string `json:"file,omitempty"`
	Version  string `json:"version,omitempty"`
	Task     string `json:"task,omitempty"`
	// Info carries metadata about the model itself (parameter count,
	// quantization, context length, architecture). It never participates in
	// deployment composition — same advisory nature as the hardware-verified
	// annotation. The model catalog card / show page renders it per variant.
	// Optional and forward-compatible; legacy specs omit it. Defined in
	// model_info_types.go.
	Info *ModelInfo `json:"info,omitempty"`
}

type EndpointEngineSpec struct {
	Engine  string `json:"engine,omitempty"`
	Version string `json:"version,omitempty"`
}

type ResourceSpec struct {
	CPU         *string           `json:"cpu,omitempty"`
	GPU         *string           `json:"gpu,omitempty"`
	Accelerator map[string]string `json:"accelerator,omitempty"`
	Memory      *string           `json:"memory,omitempty"`
}

type ReplicaSpec struct {
	Num *int `json:"num,omitempty"`
}

// EndpointKVCacheSpec selects an optional KV cache integration.
type EndpointKVCacheSpec struct {
	Provider string          `json:"provider"`
	Options  json.RawMessage `json:"options,omitempty"`
}

// EndpointKVCacheStatus carries state owned by the selected provider.
type EndpointKVCacheStatus struct {
	Provider string          `json:"provider"`
	Details  json.RawMessage `json:"details,omitempty"`
}

type EndpointSpec struct {
	KVCache           *EndpointKVCacheSpec `json:"kv_cache,omitempty"`
	Cluster           string               `json:"cluster,omitempty"`
	Model             *ModelSpec           `json:"model,omitempty"`
	Engine            *EndpointEngineSpec  `json:"engine,omitempty"`
	Resources         *ResourceSpec        `json:"resources,omitempty"`
	Replicas          ReplicaSpec          `json:"replicas,omitempty"`
	DeploymentOptions map[string]any       `json:"deployment_options,omitempty"`
	Variables         map[string]any       `json:"variables,omitempty"`
	Env               map[string]string    `json:"env,omitempty"`
}

// StartupTimeoutSecondsKey is the deployment_options key carrying the
// per-endpoint Kubernetes startup window.
const StartupTimeoutSecondsKey = "startup_timeout_seconds"

// StartupTimeoutSeconds returns the configured startup window, or 0 when unset.
// The API and the orchestrator share this rule, so the API does not store a
// value the deployment always refuses.
func (s *EndpointSpec) StartupTimeoutSeconds() (int, error) {
	raw, ok := s.DeploymentOptions[StartupTimeoutSecondsKey]
	if !ok {
		return 0, nil
	}

	text := fmt.Sprintf("%v", raw)
	// JSON numbers decode to float64, which %v prints as 1e+06 from a million up.
	if number, isFloat := raw.(float64); isFloat {
		text = strconv.FormatFloat(number, 'f', -1, 64)
	}

	seconds, err := strconv.Atoi(text)
	if err != nil || seconds <= 0 {
		return 0, fmt.Errorf("deployment_options.%s must be a positive integer, got %s", StartupTimeoutSecondsKey, text)
	}

	// Kubernetes stores the progress deadline as an int32.
	if seconds > math.MaxInt32 {
		return 0, fmt.Errorf("deployment_options.%s must not exceed %d, got %s", StartupTimeoutSecondsKey, math.MaxInt32, text)
	}

	return seconds, nil
}

type EndpointPhase string

const (
	EndpointPhasePENDING          EndpointPhase = "Pending"
	EndpointPhaseRUNNING          EndpointPhase = "Running"
	EndpointPhaseFAILED           EndpointPhase = "Failed"
	EndpointPhaseDELETED          EndpointPhase = "Deleted"
	EndpointPhasePAUSED           EndpointPhase = "Paused"
	EndpointPhaseDEPLOYING        EndpointPhase = "Deploying"
	EndpointPhaseMODELDOWNLOADING EndpointPhase = "ModelDownloading"
	EndpointPhaseDELETING         EndpointPhase = "Deleting"
)

type EndpointStatus struct {
	// ServedModels preserves the order reported by the inference instance's /v1/models API.
	ServedModels       []string               `json:"served_models,omitempty"`
	KVCache            *EndpointKVCacheStatus `json:"kv_cache,omitempty"`
	Phase              EndpointPhase          `json:"phase,omitempty"`
	ServiceURL         string                 `json:"service_url,omitempty"`
	LastTransitionTime string                 `json:"last_transition_time,omitempty"`
	ErrorMessage       string                 `json:"error_message,omitempty"`
	// ModelDownloadCompletedHash is reserved for future model download tracking extensions,
	// such as node- or replica-level completion metadata. It must not be used alone as
	// proof that the current node or replica has completed downloading.
	ModelDownloadCompletedHash *string                 `json:"model_download_completed_hash,omitempty"`
	Resources                  *EndpointResourceStatus `json:"resources,omitempty"`
}

type EndpointResourceStatus struct {
	// ReadyReplicas is the number of replicas currently ready to serve traffic.
	// Orchestrators populate it whenever deployment readiness is observable,
	// including transitional phases such as Deploying and ModelDownloading.
	ReadyReplicas int                       `json:"ready_replicas,omitempty"`
	Replicas      []ReplicaDeviceAllocation `json:"replicas,omitempty"`
	Summary       *EndpointResourceSummary  `json:"summary,omitempty"`
}

type ReplicaDeviceAllocation struct {
	// CPUCores and MemoryGiB are scheduler reservations in cores and GiB, not live usage or limits.
	// Nil means unknown; zero means no reservation for that resource.
	CPUCores           *float64           `json:"cpu_cores,omitempty"`
	MemoryGiB          *float64           `json:"memory_gib,omitempty"`
	InstanceID         string             `json:"instance_id"`
	ReplicaID          string             `json:"replica_id,omitempty"`
	NodeID             string             `json:"node_id,omitempty"`
	ContainerID        string             `json:"container_id,omitempty"`
	ModelWeightsMiB    *float64           `json:"model_weights_mib,omitempty"`
	KVCacheCapacityMiB *float64           `json:"kv_cache_capacity_mib,omitempty"`
	Devices            []DeviceAllocation `json:"devices,omitempty"`
}

type DeviceAllocation struct {
	UUID          string `json:"uuid"`
	Product       string `json:"product"`
	Order         *int   `json:"order,omitempty"`
	VDeviceIndex  string `json:"vdevice_index,omitempty"`
	MemoryMiB     int64  `json:"memory_mib"`
	UsedMemoryMiB int64  `json:"used_memory_mib,omitempty"`
	CoreUnits     int64  `json:"core_units"`
	NodeID        string `json:"node_id"`
}

type EndpointResourceSummary struct {
	Products map[AcceleratorProduct]*ProductUsage `json:"products,omitempty"`
}

type ProductUsage struct {
	MemoryMiB int64 `json:"memory_mib"`
	CoreUnits int64 `json:"core_units"`
}

type Endpoint struct {
	ID         int             `json:"id,omitempty"`
	APIVersion string          `json:"api_version,omitempty"`
	Kind       string          `json:"kind,omitempty"`
	Metadata   *Metadata       `json:"metadata,omitempty"`
	Spec       *EndpointSpec   `json:"spec,omitempty"`
	Status     *EndpointStatus `json:"status,omitempty"`
}

func (e Endpoint) Key() string {
	if e.Metadata == nil {
		return "default" + "-" + "endpint" + "-" + strconv.Itoa(e.ID)
	}

	if e.Metadata.Workspace == "" {
		return "default" + "-" + "endpint" + "-" + strconv.Itoa(e.ID) + "-" + e.Metadata.Name
	}

	return e.Metadata.Workspace + "-" + "endpint" + "-" + strconv.Itoa(e.ID) + "-" + e.Metadata.Name
}

func (obj *Endpoint) GetName() string {
	if obj.Metadata == nil {
		return ""
	}

	return obj.Metadata.Name
}

func (obj *Endpoint) GetWorkspace() string {
	if obj.Metadata == nil {
		return ""
	}

	return obj.Metadata.Workspace
}

func (obj *Endpoint) GetLabels() map[string]string {
	if obj.Metadata == nil {
		return nil
	}

	return obj.Metadata.Labels
}

func (obj *Endpoint) SetLabels(labels map[string]string) {
	if obj.Metadata == nil {
		obj.Metadata = &Metadata{}
	}

	obj.Metadata.Labels = labels
}

func (obj *Endpoint) GetAnnotations() map[string]string {
	if obj.Metadata == nil {
		return nil
	}

	return obj.Metadata.Annotations
}

func (obj *Endpoint) SetAnnotations(annotations map[string]string) {
	if obj.Metadata == nil {
		obj.Metadata = &Metadata{}
	}

	obj.Metadata.Annotations = annotations
}

func (obj *Endpoint) GetCreationTimestamp() string {
	if obj.Metadata == nil {
		return ""
	}

	return obj.Metadata.CreationTimestamp
}

func (obj *Endpoint) GetUpdateTimestamp() string {
	if obj.Metadata == nil {
		return ""
	}

	return obj.Metadata.UpdateTimestamp
}

func (obj *Endpoint) GetDeletionTimestamp() string {
	if obj.Metadata == nil {
		return ""
	}

	return obj.Metadata.DeletionTimestamp
}

func (obj *Endpoint) GetSpec() any {
	return obj.Spec
}

func (obj *Endpoint) GetStatus() any {
	return obj.Status
}

func (obj *Endpoint) GetKind() string {
	return obj.Kind
}

func (obj *Endpoint) SetKind(kind string) {
	obj.Kind = kind
}

func (obj *Endpoint) GetID() string {
	return strconv.Itoa(obj.ID)
}

func (obj *Endpoint) SetID(id string) {
	obj.ID, _ = strconv.Atoi(id)
}

func (obj *Endpoint) GetMetadata() any {
	return obj.Metadata
}

// EndpointList is a list of Endpoint resources
type EndpointList struct {
	Kind  string     `json:"kind"`
	Items []Endpoint `json:"items"`
}

func (in *EndpointList) GetKind() string {
	return in.Kind
}

func (in *EndpointList) SetKind(kind string) {
	in.Kind = kind
}

func (in *EndpointList) GetItems() []scheme.Object {
	var objs []scheme.Object
	for i := range in.Items {
		objs = append(objs, &in.Items[i])
	}

	return objs
}

func (in *EndpointList) SetItems(objs []scheme.Object) {
	items := make([]Endpoint, len(objs))
	for i, obj := range objs {
		items[i] = *obj.(*Endpoint) //nolint:errcheck
	}

	in.Items = items
}
