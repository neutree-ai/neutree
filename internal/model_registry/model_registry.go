package model_registry

import (
	"context"
	"io"
	"time"

	"github.com/pkg/errors"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/model_registry/bentoml"
	"github.com/neutree-ai/neutree/internal/nfs"
)

var (
	// ErrNotSupported is returned by a registry that cannot perform an operation
	// at all, as opposed to one that tried and failed. Callers should test for it
	// with errors.Is and translate it into a "this registry kind cannot do that"
	// response rather than a server error.
	ErrNotSupported = errors.New("operation not supported by this model registry")
	// ErrNotFound is returned when the registry is reachable but the requested
	// object is not there.
	ErrNotFound = errors.New("not found in model registry")
	// ErrStorageUnavailable is returned when the registry's backing storage went
	// away underneath a read — an NFS mount that disappeared, most often. It is
	// deliberately distinct from ErrNotFound and from an empty listing: both of
	// those are statements about the registry's contents, and reporting a storage
	// outage as either tells the caller something false about what it holds.
	// Retrying is the right response.
	ErrStorageUnavailable = errors.New("model registry storage is temporarily unavailable")
	// ErrMountBusy is returned when a registry's backing mount could not be torn
	// down because other clients are still reading through it. Callers that were
	// tearing it down for their own reasons can carry on; callers that need it
	// gone should retry.
	ErrMountBusy = nfs.ErrMountBusy
)

type ListOption struct {
	Search string
	// Offset and Limit page the result. Offset past the end yields an empty page,
	// not an error. Paging is only coherent because the underlying listing is
	// ordered — see the sort in convertBentoMLModelsToGeneralModels.
	Offset int
	Limit  int
}

// ModelPage is one page of a listing plus the number of models that matched the
// search before Offset and Limit were applied, so a caller can render paging
// without fetching everything.
//
// Total is nil when the registry cannot state how many matched. That is a real
// answer, not a placeholder: reporting the page size instead would tell a client
// it had reached the end of a listing it had barely started.
type ModelPage struct {
	Models []v1.GeneralModel
	Total  *int
}

// KnownTotal builds a Total for a registry that can count its own contents.
func KnownTotal(total int) *int {
	return &total
}

// MaxReadmeBytes caps how much of a model's README is read. A README is content
// from outside this system, so the limit is applied while reading rather than to
// the response: the failure mode to avoid is an unbounded read.
const MaxReadmeBytes = 1 << 20

// Readme is a model's README exactly as stored. It is markdown and must stay
// markdown — rendering it to HTML server-side would make every client that
// displays it an injection target.
type Readme struct {
	// Content is the markdown, truncated to MaxReadmeBytes.
	Content string
	// Truncated says the file was longer than MaxReadmeBytes, so a reader can say
	// so rather than presenting a cut document as complete.
	Truncated bool
}

// RegistryUsage is a raw observation of what a registry's backing storage holds.
// It is what the registry can see; turning it into a status is the aggregator's
// job.
type RegistryUsage struct {
	// ModelCount is the number of distinct model names.
	ModelCount int
	// StorageBytes is the on-disk size of the model tree, obtained by walking it.
	StorageBytes int64
}

// ModelRegistry defines the interface for model registry operations
type ModelRegistry interface {
	// Basic registry operations
	ListModels(option ListOption) (*ModelPage, error)
	Connect() error
	Disconnect() error
	HealthyCheck() error

	// Model operations
	GetModelVersion(name, version string) (*v1.ModelVersion, error)
	// GetModelDetail returns everything known about one model version: what the
	// registry records about it plus whatever its checkpoint files state. It is
	// the read path for a model's detail view and is the expensive one — it opens
	// the checkpoint. GetModelVersion stays the cheap call for code that only
	// needs to resolve a version or read its recorded metadata.
	GetModelDetail(name, version string) (*v1.ModelVersion, error)
	// GetReadme returns the model's README.md verbatim, capped at MaxReadmeBytes.
	// It wraps ErrNotFound when the model has no README and ErrNotSupported when
	// the registry cannot serve one; callers distinguish the two, so they must not
	// be collapsed.
	GetReadme(name, version string) (*Readme, error)
	DeleteModel(name, version string) error
	// ImportModel publishes a pushed archive. An existing version is refused
	// unless force is set; whether it may be replaced is the caller's check.
	ImportModel(reader io.Reader, name, version string, force bool, progress io.Writer) error
	ExportModel(name, version, outputPath string) error
	GetModelPath(name, version string) (string, error)
	// SetManualModelInfo records the model info fields a user filled in by hand,
	// replacing any previously recorded set. Registries that do not carry
	// user-supplied metadata wrap ErrNotSupported.
	SetManualModelInfo(name, version string, info *v1.ModelInfo) error

	// CollectUsage walks the registry's backing storage and reports what it
	// currently holds. Registries whose storage is not ours to measure wrap
	// ErrNotSupported.
	CollectUsage() (*RegistryUsage, error)

	// GetNFSVersion returns the NFS protocol version (e.g. "3", "4", "4.1")
	// detected from the control-plane mount. Returns empty string for non-NFS registries.
	GetNFSVersion() (string, error)
}

// InboxRegistry is implemented by registries whose store has an inbox/ that
// directories can be imported from in place: BentoML over NFS.
type InboxRegistry interface {
	EnsureInbox() error
	// CleanupInbox returns stale claims to inbox/ and deletes stale staging
	// entries that a crashed import left behind.
	CleanupInbox(now time.Time) error
	ListInbox(ctx context.Context) ([]bentoml.InboxEntry, error)
	ImportFromInbox(ctx context.Context, dir, name, version string, force bool) (*v1.ModelVersion, []bentoml.Problem, error)
}

// UploadRegistry is implemented by registries whose store is a BentoML tree on
// a filesystem this process writes, file:// and nfs://, so a model can be
// uploaded into it file by file and published with a rename.
type UploadRegistry interface {
	// UploadRoot returns the store's root once it is known to be reachable.
	UploadRoot() (string, error)
	// CleanupUploads removes upload sessions idle for idleAfter (zero for the
	// default) and what a crashed publish left in .staging/.
	CleanupUploads(now time.Time, idleAfter time.Duration) error
}

type NewModelRegistryFunc func(registry *v1.ModelRegistry) (ModelRegistry, error)

var (
	NewModelRegistry NewModelRegistryFunc = new
)

func new(registry *v1.ModelRegistry) (ModelRegistry, error) {
	switch registry.Spec.Type {
	case v1.HuggingFaceModelRegistryType:
		return newHuggingFace(registry)
	case v1.ModelScopeModelRegistryType:
		return newModelScope(registry)
	case v1.BentoMLModelRegistryType:
		return newFileBased(registry)
	default:
		return nil, errors.New("unsupported model registry type: " + string(registry.Spec.Type))
	}
}
