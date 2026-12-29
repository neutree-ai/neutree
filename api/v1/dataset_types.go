package v1

import (
	"strconv"

	"github.com/neutree-ai/neutree/pkg/scheme"
)

type DatasetPhase string

const (
	DatasetPhasePENDING   DatasetPhase = "Pending"
	DatasetPhaseBUILDING  DatasetPhase = "Building"
	DatasetPhaseREADY     DatasetPhase = "Ready"
	DatasetPhaseFAILED    DatasetPhase = "Failed"
	DatasetPhaseCANCELLED DatasetPhase = "Cancelled"
	DatasetPhaseDELETED   DatasetPhase = "Deleted"
)

// Machine-readable causes for status.reason. The human-readable detail goes to
// status.error_message.
const (
	DatasetReasonInvalidSource      = "InvalidSource"
	DatasetReasonNotConfigured      = "NotConfigured"
	DatasetReasonNoMatchingRequests = "NoMatchingRequests"
	DatasetReasonContentTooLarge    = "ContentTooLarge"
	// DatasetReasonImageNotFound means that the registry of the cluster does not
	// have the image of the build job.
	DatasetReasonImageNotFound = "ImageNotFound"
	DatasetReasonJobFailed     = "JobFailed"
	DatasetReasonCancelled     = "Cancelled"
)

const (
	DatasetSourceAccessLog = "access-log"
	DatasetSourceBuiltin   = "builtin"
)

// Dataset is a set of requests to send to a model. Its spec is immutable after
// creation except for spec.cancel; the database enforces that.
type Dataset struct {
	ID         int            `json:"id,omitempty"`
	APIVersion string         `json:"api_version,omitempty"`
	Kind       string         `json:"kind,omitempty"`
	Metadata   *Metadata      `json:"metadata,omitempty"`
	Spec       *DatasetSpec   `json:"spec,omitempty"`
	Status     *DatasetStatus `json:"status,omitempty"`
}

type DatasetSpec struct {
	// SourceType is access-log or builtin. Only the control plane creates
	// builtin datasets.
	SourceType string            `json:"source_type"`
	AccessLog  *DatasetAccessLog `json:"access_log,omitempty"`
	// Cancel is the only field that may change after creation, and only from
	// false to true.
	Cancel bool `json:"cancel,omitempty"`
}

// DatasetAccessLog selects the requests a dataset is extracted from, with the
// filters of the access log API. Every filter is optional; none means every
// request of the workspace. Only successful text generation requests are used.
type DatasetAccessLog struct {
	// EndpointType is endpoint or external-endpoint, as in the access log. It
	// defaults to endpoint when Endpoint is set.
	EndpointType string `json:"endpoint_type,omitempty"`
	Endpoint     string `json:"endpoint,omitempty"`
	APIKeyID     string `json:"api_key_id,omitempty"`
	// Model matches the request model or the response model.
	Model       string `json:"model,omitempty"`
	StartTime   string `json:"start_time"`
	EndTime     string `json:"end_time"`
	MaxRequests *int   `json:"max_requests,omitempty"`
}

const (
	DatasetEndpointTypeEndpoint         = "endpoint"
	DatasetEndpointTypeExternalEndpoint = "external-endpoint"
)

type DatasetStatus struct {
	Phase              DatasetPhase `json:"phase,omitempty"`
	Reason             string       `json:"reason,omitempty"`
	ErrorMessage       string       `json:"error_message,omitempty"`
	LastTransitionTime string       `json:"last_transition_time,omitempty"`
	// JobID is the database ID of the job that builds the content. The source
	// route serves access log records to this job only.
	JobID         int             `json:"job_id,omitempty"`
	ContentSHA256 string          `json:"content_sha256,omitempty"`
	ContentSize   int64           `json:"content_size,omitempty"`
	Summary       *DatasetSummary `json:"summary,omitempty"`
}

// DatasetSummary describes the content, so lists do not have to read it.
type DatasetSummary struct {
	Requests     int               `json:"requests"`
	InputTokens  DatasetTokenStats `json:"input_tokens"`
	OutputTokens DatasetTokenStats `json:"output_tokens"`
	// The histograms are left out of the copy in a Benchmark.
	InputHistogram  *DatasetHistogram `json:"input_histogram,omitempty"`
	OutputHistogram *DatasetHistogram `json:"output_histogram,omitempty"`
	// SharedPrefixRatio is null when no request has prefix information.
	SharedPrefixRatio     *float64 `json:"shared_prefix_ratio"`
	PrefixUnknownRequests int      `json:"prefix_unknown_requests"`
	ExcludedRequests      int      `json:"excluded_requests"`
	// The time range the requests cover, and whether max_requests cut it
	// short. Built-in datasets have none of these.
	CoveredStart string `json:"covered_start,omitempty"`
	CoveredEnd   string `json:"covered_end,omitempty"`
	Truncated    *bool  `json:"truncated,omitempty"`
}

type DatasetTokenStats struct {
	Mean float64 `json:"mean"`
	P50  float64 `json:"p50"`
	P90  float64 `json:"p90"`
	Max  float64 `json:"max"`
}

type DatasetHistogram struct {
	Edges  []float64 `json:"edges"`
	Counts []int     `json:"counts"`
}

// IsTerminal reports whether the phase is final. Deleted is not included: it
// belongs to the soft-delete flow.
func (p DatasetPhase) IsTerminal() bool {
	switch p {
	case DatasetPhaseREADY, DatasetPhaseFAILED, DatasetPhaseCANCELLED:
		return true
	default:
		return false
	}
}

func (obj *Dataset) GetName() string {
	if obj.Metadata == nil {
		return ""
	}

	return obj.Metadata.Name
}

func (obj *Dataset) GetWorkspace() string {
	if obj.Metadata == nil {
		return ""
	}

	return obj.Metadata.Workspace
}

func (obj *Dataset) GetLabels() map[string]string {
	if obj.Metadata == nil {
		return nil
	}

	return obj.Metadata.Labels
}

func (obj *Dataset) SetLabels(labels map[string]string) {
	if obj.Metadata == nil {
		obj.Metadata = &Metadata{}
	}

	obj.Metadata.Labels = labels
}

func (obj *Dataset) GetAnnotations() map[string]string {
	if obj.Metadata == nil {
		return nil
	}

	return obj.Metadata.Annotations
}

func (obj *Dataset) SetAnnotations(annotations map[string]string) {
	if obj.Metadata == nil {
		obj.Metadata = &Metadata{}
	}

	obj.Metadata.Annotations = annotations
}

func (obj *Dataset) GetCreationTimestamp() string {
	if obj.Metadata == nil {
		return ""
	}

	return obj.Metadata.CreationTimestamp
}

func (obj *Dataset) GetUpdateTimestamp() string {
	if obj.Metadata == nil {
		return ""
	}

	return obj.Metadata.UpdateTimestamp
}

func (obj *Dataset) GetDeletionTimestamp() string {
	if obj.Metadata == nil {
		return ""
	}

	return obj.Metadata.DeletionTimestamp
}

func (obj *Dataset) GetSpec() interface{} {
	return obj.Spec
}

func (obj *Dataset) GetStatus() interface{} {
	return obj.Status
}

func (obj *Dataset) GetKind() string {
	return obj.Kind
}

func (obj *Dataset) SetKind(kind string) {
	obj.Kind = kind
}

func (obj *Dataset) GetID() string {
	return strconv.Itoa(obj.ID)
}

func (obj *Dataset) SetID(id string) {
	obj.ID, _ = strconv.Atoi(id)
}

func (obj *Dataset) GetMetadata() interface{} {
	return obj.Metadata
}

// DatasetList is a list of Dataset resources
type DatasetList struct {
	Kind  string    `json:"kind"`
	Items []Dataset `json:"items"`
}

func (in *DatasetList) GetKind() string {
	return in.Kind
}

func (in *DatasetList) SetKind(kind string) {
	in.Kind = kind
}

func (in *DatasetList) GetItems() []scheme.Object {
	var objs []scheme.Object
	for i := range in.Items {
		objs = append(objs, &in.Items[i])
	}

	return objs
}

func (in *DatasetList) SetItems(objs []scheme.Object) {
	items := make([]Dataset, len(objs))
	for i, obj := range objs {
		items[i] = *obj.(*Dataset) //nolint:errcheck
	}

	in.Items = items
}
