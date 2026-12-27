package v1

import (
	"strconv"

	"github.com/neutree-ai/neutree/pkg/scheme"
)

type JobPhase string

const (
	JobPhasePENDING   JobPhase = "Pending"
	JobPhaseRUNNING   JobPhase = "Running"
	JobPhaseSUCCEEDED JobPhase = "Succeeded"
	JobPhaseFAILED    JobPhase = "Failed"
	JobPhaseCANCELLED JobPhase = "Cancelled"
	JobPhaseDELETED   JobPhase = "Deleted"
)

// Short machine-readable causes for status.reason. The human-readable detail
// goes to status.error_message.
const (
	JobReasonExitCode     = "ExitCode"
	JobReasonTimeout      = "Timeout"
	JobReasonCancelled    = "Cancelled"
	JobReasonRuntimeSetup = "RuntimeSetupFailed"
	JobReasonInvalidInput = "InvalidInput"
)

// Job is a single run of a container to completion on one cluster. Unlike an
// Endpoint it does not converge to a desired state: the spec is immutable after
// creation except for spec.cancel, and a change of parameters is a new Job.
type Job struct {
	ID         int        `json:"id,omitempty"`
	APIVersion string     `json:"api_version,omitempty"`
	Kind       string     `json:"kind,omitempty"`
	Metadata   *Metadata  `json:"metadata,omitempty"`
	Spec       *JobSpec   `json:"spec,omitempty"`
	Status     *JobStatus `json:"status,omitempty"`
}

type JobSpec struct {
	Cluster string `json:"cluster"`
	// Image is used as given. On a Ray (ssh) cluster it must contain the Ray
	// version the cluster runs, because Ray starts its job supervisor inside it.
	Image   string            `json:"image"`
	Command []string          `json:"command"`
	Env     map[string]string `json:"env,omitempty"`
	// Resources is per job; a job runs as a single worker.
	Resources *ResourceSpec `json:"resources,omitempty"`
	// TimeoutSeconds bounds the running time. On Kubernetes it also counts
	// scheduling and image pull, because the clock starts with the Job object.
	TimeoutSeconds *int `json:"timeout_seconds,omitempty"`
	// Cancel is the only field that may change after creation, and only from
	// false to true.
	Cancel bool `json:"cancel,omitempty"`
}

type JobStatus struct {
	Phase              JobPhase `json:"phase,omitempty"`
	Reason             string   `json:"reason,omitempty"`
	ErrorMessage       string   `json:"error_message,omitempty"`
	LastTransitionTime string   `json:"last_transition_time,omitempty"`
	StartTime          string   `json:"start_time,omitempty"`
	CompletionTime     string   `json:"completion_time,omitempty"`
	ExitCode           *int     `json:"exit_code,omitempty"`
	// RuntimeRef names the object on the cluster: the batch/v1 Job name on
	// Kubernetes, or the submission ID on Ray.
	RuntimeRef string `json:"runtime_ref,omitempty"`
}

// JobArtifact describes a file a job uploaded. The content is downloaded
// separately.
type JobArtifact struct {
	Name        string `json:"name"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
	CreatedAt   string `json:"created_at,omitempty"`
	UpdatedAt   string `json:"updated_at,omitempty"`
}

// IsTerminal reports whether the phase is final for the run. Deleted is not
// included: it belongs to the soft-delete flow, not to the run.
func (p JobPhase) IsTerminal() bool {
	switch p {
	case JobPhaseSUCCEEDED, JobPhaseFAILED, JobPhaseCANCELLED:
		return true
	default:
		return false
	}
}

// Ended reports whether the job has finished or is being deleted.
func (obj *Job) Ended() bool {
	if obj.GetDeletionTimestamp() != "" {
		return true
	}

	return obj.Status != nil && (obj.Status.Phase.IsTerminal() || obj.Status.Phase == JobPhaseDELETED)
}

func (obj *Job) GetName() string {
	if obj.Metadata == nil {
		return ""
	}

	return obj.Metadata.Name
}

func (obj *Job) GetWorkspace() string {
	if obj.Metadata == nil {
		return ""
	}

	return obj.Metadata.Workspace
}

func (obj *Job) GetLabels() map[string]string {
	if obj.Metadata == nil {
		return nil
	}

	return obj.Metadata.Labels
}

func (obj *Job) SetLabels(labels map[string]string) {
	if obj.Metadata == nil {
		obj.Metadata = &Metadata{}
	}

	obj.Metadata.Labels = labels
}

func (obj *Job) GetAnnotations() map[string]string {
	if obj.Metadata == nil {
		return nil
	}

	return obj.Metadata.Annotations
}

func (obj *Job) SetAnnotations(annotations map[string]string) {
	if obj.Metadata == nil {
		obj.Metadata = &Metadata{}
	}

	obj.Metadata.Annotations = annotations
}

func (obj *Job) GetCreationTimestamp() string {
	if obj.Metadata == nil {
		return ""
	}

	return obj.Metadata.CreationTimestamp
}

func (obj *Job) GetUpdateTimestamp() string {
	if obj.Metadata == nil {
		return ""
	}

	return obj.Metadata.UpdateTimestamp
}

func (obj *Job) GetDeletionTimestamp() string {
	if obj.Metadata == nil {
		return ""
	}

	return obj.Metadata.DeletionTimestamp
}

func (obj *Job) GetSpec() interface{} {
	return obj.Spec
}

func (obj *Job) GetStatus() interface{} {
	return obj.Status
}

func (obj *Job) GetKind() string {
	return obj.Kind
}

func (obj *Job) SetKind(kind string) {
	obj.Kind = kind
}

func (obj *Job) GetID() string {
	return strconv.Itoa(obj.ID)
}

func (obj *Job) SetID(id string) {
	obj.ID, _ = strconv.Atoi(id)
}

func (obj *Job) GetMetadata() interface{} {
	return obj.Metadata
}

// JobList is a list of Job resources
type JobList struct {
	Kind  string `json:"kind"`
	Items []Job  `json:"items"`
}

func (in *JobList) GetKind() string {
	return in.Kind
}

func (in *JobList) SetKind(kind string) {
	in.Kind = kind
}

func (in *JobList) GetItems() []scheme.Object {
	var objs []scheme.Object
	for i := range in.Items {
		objs = append(objs, &in.Items[i])
	}

	return objs
}

func (in *JobList) SetItems(objs []scheme.Object) {
	items := make([]Job, len(objs))
	for i, obj := range objs {
		items[i] = *obj.(*Job) //nolint:errcheck
	}

	in.Items = items
}
