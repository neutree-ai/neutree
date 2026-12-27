package v1

import (
	"strconv"

	"github.com/neutree-ai/neutree/pkg/scheme"
)

type BenchmarkPhase string

const (
	BenchmarkPhasePENDING   BenchmarkPhase = "Pending"
	BenchmarkPhaseRUNNING   BenchmarkPhase = "Running"
	BenchmarkPhaseSUCCEEDED BenchmarkPhase = "Succeeded"
	BenchmarkPhaseFAILED    BenchmarkPhase = "Failed"
	BenchmarkPhaseCANCELLED BenchmarkPhase = "Cancelled"
	BenchmarkPhaseDELETED   BenchmarkPhase = "Deleted"
)

// Machine-readable causes for status.reason. The human-readable detail goes to
// status.error_message.
const (
	BenchmarkReasonInvalidTarget        = "InvalidTarget"
	BenchmarkReasonNotConfigured        = "NotConfigured"
	BenchmarkReasonDatasetUnavailable   = "DatasetUnavailable"
	BenchmarkReasonRequestsTooLong      = "RequestsTooLong"
	BenchmarkReasonEndpointUnreachable  = "EndpointUnreachable"
	BenchmarkReasonNoSuccessfulRequests = "NoSuccessfulRequests"
	// BenchmarkReasonImageNotFound means that the registry of the cluster does
	// not have the image of the benchmark job.
	BenchmarkReasonImageNotFound = "ImageNotFound"
	BenchmarkReasonJobFailed     = "JobFailed"
	BenchmarkReasonCancelled     = "Cancelled"
)

type BenchmarkLevelState string

const (
	BenchmarkLevelWAITING   BenchmarkLevelState = "waiting"
	BenchmarkLevelRUNNING   BenchmarkLevelState = "running"
	BenchmarkLevelCOMPLETED BenchmarkLevelState = "completed"
	BenchmarkLevelTIMEDOUT  BenchmarkLevelState = "timed_out"
	// BenchmarkLevelFAILED means that no request succeeded.
	BenchmarkLevelFAILED BenchmarkLevelState = "failed"
	// BenchmarkLevelINCOMPLETE means that the benchmark ended first.
	BenchmarkLevelINCOMPLETE BenchmarkLevelState = "incomplete"
)

// Benchmark measures an endpoint with the requests of a dataset, at one or
// more concurrencies. Its spec is immutable after creation except for
// spec.cancel; the database enforces that.
type Benchmark struct {
	ID         int              `json:"id,omitempty"`
	APIVersion string           `json:"api_version,omitempty"`
	Kind       string           `json:"kind,omitempty"`
	Metadata   *Metadata        `json:"metadata,omitempty"`
	Spec       *BenchmarkSpec   `json:"spec,omitempty"`
	Status     *BenchmarkStatus `json:"status,omitempty"`
}

type BenchmarkSpec struct {
	// Endpoint and Dataset are names in the same workspace.
	Endpoint string `json:"endpoint"`
	Dataset  string `json:"dataset"`
	// Levels run in this order; the concurrency increases from level to level.
	Levels              []BenchmarkLevel `json:"levels"`
	LevelTimeoutSeconds *int             `json:"level_timeout_seconds,omitempty"`
	// Cancel is the only field that may change after creation, and only from
	// false to true.
	Cancel bool `json:"cancel,omitempty"`
}

type BenchmarkLevel struct {
	Concurrency int `json:"concurrency"`
	// Requests defaults to 10 times the concurrency, at least 20.
	Requests *int `json:"requests,omitempty"`
}

type BenchmarkStatus struct {
	Phase              BenchmarkPhase `json:"phase,omitempty"`
	Reason             string         `json:"reason,omitempty"`
	ErrorMessage       string         `json:"error_message,omitempty"`
	LastTransitionTime string         `json:"last_transition_time,omitempty"`
	// StartTime is when the first level started.
	StartTime      string `json:"start_time,omitempty"`
	CompletionTime string `json:"completion_time,omitempty"`
	// JobID is the database ID of the job that sends the requests. The run
	// route hands the gateway key to this job only.
	JobID int `json:"job_id,omitempty"`
	// Target and Dataset are snapshots from the start of the benchmark.
	Target  *BenchmarkTarget  `json:"target,omitempty"`
	Dataset *BenchmarkDataset `json:"dataset,omitempty"`
	// Levels has one entry for each of spec.levels: progress and results.
	Levels []BenchmarkLevelStatus `json:"levels,omitempty"`
}

// BenchmarkTarget describes the endpoint. It leaves out spec.env, which may
// contain secrets.
type BenchmarkTarget struct {
	Cluster       string        `json:"cluster"`
	Model         string        `json:"model"`
	ModelVersion  string        `json:"model_version"`
	ServedModel   string        `json:"served_model"`
	Engine        string        `json:"engine"`
	EngineVersion string        `json:"engine_version"`
	EngineArgs    any           `json:"engine_args"`
	Replicas      int           `json:"replicas"`
	Resources     *ResourceSpec `json:"resources"`
}

type BenchmarkDataset struct {
	ID            int    `json:"id"`
	Name          string `json:"name"`
	DisplayName   string `json:"display_name"`
	SourceType    string `json:"source_type"`
	ContentSHA256 string `json:"content_sha256"`
	// Summary is without the histograms.
	Summary *DatasetSummary `json:"summary"`
}

// BenchmarkLevelStatus is also the format of the entries of result.json, which
// the job uploads. The metrics are null until the level ends, and stay null
// when no request succeeded.
type BenchmarkLevelStatus struct {
	Concurrency           int                  `json:"concurrency"`
	Requests              int                  `json:"requests"`
	State                 BenchmarkLevelState  `json:"state"`
	Succeeded             int                  `json:"succeeded"`
	Failed                int                  `json:"failed"`
	DurationSeconds       *float64             `json:"duration_seconds"`
	OutputTokensPerSecond *float64             `json:"output_tokens_per_second"`
	RequestsPerSecond     *float64             `json:"requests_per_second"`
	TTFTMs                *BenchmarkLatency    `json:"ttft_ms"`
	TPOTMs                *BenchmarkLatency    `json:"tpot_ms"`
	InputTokensMean       *float64             `json:"input_tokens_mean"`
	OutputTokensMean      *float64             `json:"output_tokens_mean"`
	CacheHitRatio         *float64             `json:"cache_hit_ratio"`
	SkippedTooLong        int                  `json:"skipped_too_long"`
	Error                 *BenchmarkLevelError `json:"error"`
}

type BenchmarkLatency struct {
	Mean float64 `json:"mean"`
	P50  float64 `json:"p50"`
	P90  float64 `json:"p90"`
	P99  float64 `json:"p99"`
}

// BenchmarkLevelError is the most frequent failure of a level.
type BenchmarkLevelError struct {
	// Status is the HTTP status, null when there was no response.
	Status  *int   `json:"status"`
	Message string `json:"message"`
	Count   int    `json:"count"`
}

// IsTerminal reports whether the phase is final. Deleted is not included: it
// belongs to the soft-delete flow.
func (p BenchmarkPhase) IsTerminal() bool {
	switch p {
	case BenchmarkPhaseSUCCEEDED, BenchmarkPhaseFAILED, BenchmarkPhaseCANCELLED:
		return true
	default:
		return false
	}
}

func (obj *Benchmark) GetName() string {
	if obj.Metadata == nil {
		return ""
	}

	return obj.Metadata.Name
}

func (obj *Benchmark) GetWorkspace() string {
	if obj.Metadata == nil {
		return ""
	}

	return obj.Metadata.Workspace
}

func (obj *Benchmark) GetLabels() map[string]string {
	if obj.Metadata == nil {
		return nil
	}

	return obj.Metadata.Labels
}

func (obj *Benchmark) SetLabels(labels map[string]string) {
	if obj.Metadata == nil {
		obj.Metadata = &Metadata{}
	}

	obj.Metadata.Labels = labels
}

func (obj *Benchmark) GetAnnotations() map[string]string {
	if obj.Metadata == nil {
		return nil
	}

	return obj.Metadata.Annotations
}

func (obj *Benchmark) SetAnnotations(annotations map[string]string) {
	if obj.Metadata == nil {
		obj.Metadata = &Metadata{}
	}

	obj.Metadata.Annotations = annotations
}

func (obj *Benchmark) GetCreationTimestamp() string {
	if obj.Metadata == nil {
		return ""
	}

	return obj.Metadata.CreationTimestamp
}

func (obj *Benchmark) GetUpdateTimestamp() string {
	if obj.Metadata == nil {
		return ""
	}

	return obj.Metadata.UpdateTimestamp
}

func (obj *Benchmark) GetDeletionTimestamp() string {
	if obj.Metadata == nil {
		return ""
	}

	return obj.Metadata.DeletionTimestamp
}

func (obj *Benchmark) GetSpec() interface{} {
	return obj.Spec
}

func (obj *Benchmark) GetStatus() interface{} {
	return obj.Status
}

func (obj *Benchmark) GetKind() string {
	return obj.Kind
}

func (obj *Benchmark) SetKind(kind string) {
	obj.Kind = kind
}

func (obj *Benchmark) GetID() string {
	return strconv.Itoa(obj.ID)
}

func (obj *Benchmark) SetID(id string) {
	obj.ID, _ = strconv.Atoi(id)
}

func (obj *Benchmark) GetMetadata() interface{} {
	return obj.Metadata
}

// BenchmarkList is a list of Benchmark resources
type BenchmarkList struct {
	Kind  string      `json:"kind"`
	Items []Benchmark `json:"items"`
}

func (in *BenchmarkList) GetKind() string {
	return in.Kind
}

func (in *BenchmarkList) SetKind(kind string) {
	in.Kind = kind
}

func (in *BenchmarkList) GetItems() []scheme.Object {
	var objs []scheme.Object
	for i := range in.Items {
		objs = append(objs, &in.Items[i])
	}

	return objs
}

func (in *BenchmarkList) SetItems(objs []scheme.Object) {
	items := make([]Benchmark, len(objs))
	for i, obj := range objs {
		items[i] = *obj.(*Benchmark) //nolint:errcheck
	}

	in.Items = items
}
