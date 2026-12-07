package model_registry

import (
	"context"
	stderrors "errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/pkg/errors"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/model_registry/bentoml"
	"github.com/neutree-ai/neutree/internal/model_registry/modelmeta"
	"github.com/neutree-ai/neutree/internal/nfs"
)

// readmeFileName is the model card a private registry serves verbatim.
const readmeFileName = "README.md"

// NFSHealthCheckTimeout bounds how long a reconcile waits on a store that may
// hang: with a hard mount an unreachable export blocks file calls indefinitely.
const NFSHealthCheckTimeout = time.Minute

func convertBentoMLModelsToGeneralModels(bentomlModels []bentoml.Model, options ListOption) *ModelPage {
	// Convert to GeneralModel format
	generalModelMap := make(map[string]*v1.GeneralModel)

	for _, model := range bentomlModels {
		tmp := strings.Split(model.Tag, ":")
		if len(tmp) != 2 {
			continue
		}

		name, version := tmp[0], tmp[1]

		// Apply search filter if specified
		if options.Search != "" && !strings.Contains(name, options.Search) {
			continue
		}

		// Create GeneralModel entry if not exists
		if _, ok := generalModelMap[name]; !ok {
			generalModelMap[name] = &v1.GeneralModel{
				Name: name,
			}
		}

		// Add version information
		generalModelMap[name].Versions = append(generalModelMap[name].Versions, v1.ModelVersion{
			Name:         version,
			CreationTime: model.CreationTime,
			Size:         model.Size,
			Module:       model.Module,
			Labels:       model.Labels,
		})
	}

	// Convert map to slice
	generalModels := make([]v1.GeneralModel, 0, len(generalModelMap))
	for _, model := range generalModelMap {
		generalModels = append(generalModels, *model)
	}

	// Go randomises map iteration order, so the slice above comes out in a
	// different order on every call. Sort by name before paging: without a
	// stable order, offset/limit hand back overlapping pages that silently drop
	// models, and even a bare limit returns a different subset each request.
	sort.Slice(generalModels, func(i, j int) bool {
		return generalModels[i].Name < generalModels[j].Name
	})

	return pageOf(generalModels, options)
}

// pageOf applies Offset and Limit. An offset past the end is an empty page, not
// an error — a client paging a registry that shrank under it should see the end
// of the list, not a failure.
func pageOf(models []v1.GeneralModel, options ListOption) *ModelPage {
	page := &ModelPage{Total: KnownTotal(len(models))}

	start := options.Offset
	if start < 0 {
		start = 0
	}

	if start > len(models) {
		start = len(models)
	}

	end := len(models)
	if options.Limit > 0 && start+options.Limit < end {
		end = start + options.Limit
	}

	page.Models = models[start:end]

	return page
}

// bentomlStore is the BentoML-layout model tree both file-based registries read:
// the local one addresses it directly, the NFS one through its mount point.
type bentomlStore struct {
	path string
}

func (s *bentomlStore) ListModels(options ListOption) (*ModelPage, error) {
	// Get BentoML models
	bentomlModels, err := bentoml.ListModels(s.path)
	if err != nil {
		return nil, err
	}

	// Convert to GeneralModel format using the helper function
	return convertBentoMLModelsToGeneralModels(bentomlModels, options), nil
}

// getModel reads a model's descriptor, reporting a model or version the store
// does not hold as ErrNotFound. The bentoml package cannot name that sentinel
// itself — it is imported from here — so its own is translated at this one
// place.
func (s *bentomlStore) getModel(name, version string) (*bentoml.ModelYAML, error) {
	model, err := bentoml.GetModelDetail(s.path, name, version)
	if errors.Is(err, bentoml.ErrModelNotFound) {
		return nil, errors.Wrap(ErrNotFound, err.Error())
	}

	return model, err
}

func (s *bentomlStore) GetModelVersion(name, version string) (*v1.ModelVersion, error) {
	model, err := s.getModel(name, version)
	if err != nil {
		return nil, err
	}

	return modelVersionFromYAML(model), nil
}

func (s *bentomlStore) GetModelDetail(name, version string) (*v1.ModelVersion, error) {
	model, err := s.getModel(name, version)
	if err != nil {
		return nil, err
	}

	detail := modelVersionFromYAML(model)
	detail.Info = modelmeta.Parse(bentoml.ModelDir(s.path, model.Name, model.Version))

	manual, err := bentoml.ReadManualModelInfo(model.Metadata)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to read hand-filled model info of %s:%s", name, version)
	}

	detail.Info.MergeManual(manual)

	return detail, nil
}

func (s *bentomlStore) GetReadme(name, version string) (*Readme, error) {
	model, err := s.getModel(name, version)
	if err != nil {
		return nil, err
	}

	readmePath := filepath.Join(bentoml.ModelDir(s.path, model.Name, model.Version), readmeFileName)

	file, err := os.Open(readmePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, errors.Wrapf(ErrNotFound, "model %s:%s has no %s", name, version, readmeFileName)
		}

		return nil, errors.Wrapf(err, "failed to read %s of model %s:%s", readmeFileName, name, version)
	}
	defer file.Close()

	readme, err := readCappedReadme(file)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to read %s of model %s:%s", readmeFileName, name, version)
	}

	return readme, nil
}

// readCappedReadme reads at most MaxReadmeBytes, plus one byte so that "exactly
// at the limit" can be told from "longer than the limit".
func readCappedReadme(source io.Reader) (*Readme, error) {
	content, err := io.ReadAll(io.LimitReader(source, MaxReadmeBytes+1))
	if err != nil {
		return nil, err
	}

	if len(content) > MaxReadmeBytes {
		return &Readme{Content: string(truncateUTF8(content, MaxReadmeBytes)), Truncated: true}, nil
	}

	return &Readme{Content: string(content)}, nil
}

// truncateUTF8 cuts at or before limit without splitting a rune. A document cut
// short is expected; a character cut in half is a decoding error downstream.
func truncateUTF8(content []byte, limit int) []byte {
	if len(content) <= limit {
		return content
	}

	cut := limit
	for cut > 0 && !utf8.RuneStart(content[cut]) {
		cut--
	}

	return content[:cut]
}

func (s *bentomlStore) DeleteModel(name, version string) error {
	err := bentoml.DeleteModel(s.path, name, version)
	if errors.Is(err, bentoml.ErrModelNotFound) {
		return errors.Wrap(ErrNotFound, err.Error())
	}

	return err
}

func (s *bentomlStore) ImportModel(reader io.Reader, name, version string, force bool, progress io.Writer) error {
	return bentoml.ImportModel(s.path, reader, name, version, force, progress)
}

func (s *bentomlStore) ExportModel(name, version, outputPath string) error {
	return bentoml.ExportModel(s.path, name, version, outputPath)
}

func (s *bentomlStore) GetModelPath(name, version string) (string, error) {
	return bentoml.GetModelPath(s.path, name, version)
}

func (s *bentomlStore) StoreGeneration() (string, error) {
	return bentoml.StoreGeneration(s.path)
}

func (s *bentomlStore) CollectUsage() (*RegistryUsage, error) {
	usage, err := bentoml.CollectUsage(s.path)
	if err != nil {
		return nil, err
	}

	return &RegistryUsage{ModelCount: usage.ModelCount, StorageBytes: usage.StorageBytes}, nil
}

// SetManualModelInfo records the model info fields a user filled in by hand. The
// block is replaced wholesale, so the caller sends the complete set of overrides
// it wants kept.
func (s *bentomlStore) SetManualModelInfo(name, version string, info *v1.ModelInfo) error {
	return bentoml.WriteManualModelInfo(s.path, name, version, info)
}

// modelVersionFromYAML projects a model.yaml onto the API shape. Labels come
// along: they are what a user writes into model.yaml, and until now both read
// paths decoded into a struct that did not have them, so everything written
// there was silently unreadable.
func modelVersionFromYAML(model *bentoml.ModelYAML) *v1.ModelVersion {
	return &v1.ModelVersion{
		Name:         model.Version,
		CreationTime: model.CreationTime,
		Size:         model.Size,
		Module:       model.Module,
		Labels:       model.Labels,
	}
}

// todo: Current model repository for local file types has not yet been fully designed
// and will be improved after the design is completed.
type localFile struct {
	bentomlStore
}

func (f *localFile) Connect() error {
	return nil
}

func (f *localFile) Disconnect() error {
	return nil
}

func (f *localFile) HealthyCheck() error {
	// Try to list models to verify functionality
	if _, err := bentoml.ListModels(f.path); err != nil {
		return errors.Wrapf(err, "failed to list models at path %s", f.path)
	}

	return nil
}

func (f *localFile) UploadRoot() (string, error) {
	return f.path, nil
}

// CleanupUploads also settles publish residue: uploads publish into a local
// store too, and it has no inbox pass to do that.
func (f *localFile) CleanupUploads(now time.Time, idleAfter time.Duration) error {
	residueErr := bentoml.CleanupResidue(f.path, now)

	return stderrors.Join(residueErr, bentoml.CleanupUploadSessions(f.path, now, idleAfter))
}

func (f *localFile) GetNFSVersion() (string, error) {
	return "", nil
}

type nfsFile struct {
	bentomlStore

	nfsServerPath string

	// mu guards leased. A client is used by one request at a time, but Connect and
	// Disconnect decide whether this client owns a lease on a mount point shared
	// with every other client of the same registry, so the bookkeeping is not left
	// to chance.
	mu     sync.Mutex
	leased bool
}

// Connect takes a read lease on the registry's mount point, mounting it if it is
// not there yet. Every client of the same registry shares that one mount point,
// so holding a lease is what keeps a concurrent Disconnect elsewhere from
// unmounting the tree this client is about to read.
func (n *nfsFile) Connect() error {
	n.mu.Lock()
	defer n.mu.Unlock()

	if n.leased {
		return nil
	}

	if err := nfs.AcquireMount(n.nfsServerPath, n.path); err != nil {
		return err
	}

	n.leased = true

	return nil
}

// Disconnect means two different things depending on who calls it, and the
// difference is what this bug was about:
//
//   - A client that connected is a reader letting go. It drops its lease and
//     leaves the mount alone: the registry's other readers, and the reconcile
//     loop, are still using it.
//   - A client that never connected is a lifecycle caller — registry deletion, or
//     a reconnect after a failure — asking for the mount itself to go. That is
//     the only path that unmounts, and it is refused with ErrMountBusy while
//     readers hold leases.
func (n *nfsFile) Disconnect() error {
	n.mu.Lock()
	defer n.mu.Unlock()

	if n.leased {
		nfs.ReleaseMount(n.path)
		n.leased = false

		return nil
	}

	return nfs.Unmount(n.path)
}

// ListModels tells an empty registry apart from a mount that disappeared. Reading
// a BentoML tree whose root is gone looks exactly like reading an empty one, so
// without this check a storage failure is served as a successful empty list — and
// the caller believes the registry has no models.
func (n *nfsFile) ListModels(option ListOption) (*ModelPage, error) {
	page, err := n.bentomlStore.ListModels(option)
	if err != nil {
		return nil, n.explainStorageFailure(err)
	}

	if page.Total != nil && *page.Total == 0 {
		if mountErr := n.checkMount(); mountErr != nil {
			return nil, mountErr
		}
	}

	return page, nil
}

func (n *nfsFile) GetModelVersion(name, version string) (*v1.ModelVersion, error) {
	model, err := n.bentomlStore.GetModelVersion(name, version)
	if err != nil {
		return nil, n.explainStorageFailure(err)
	}

	return model, nil
}

func (n *nfsFile) GetModelDetail(name, version string) (*v1.ModelVersion, error) {
	detail, err := n.bentomlStore.GetModelDetail(name, version)
	if err != nil {
		return nil, n.explainStorageFailure(err)
	}

	return detail, nil
}

func (n *nfsFile) GetReadme(name, version string) (*Readme, error) {
	readme, err := n.bentomlStore.GetReadme(name, version)
	if err != nil {
		return nil, n.explainStorageFailure(err)
	}

	return readme, nil
}

// explainStorageFailure re-reads the mount before a read failure is reported as
// what it appeared to be. A file that vanished mid-read, or a model that is
// suddenly not found, is a different answer depending on whether the mount is
// still there — and "the model does not exist" is the wrong thing to tell a user
// whose storage dropped out. ESTALE is unavailable storage too: the mount is
// still listed, but the export behind it was revoked or replaced.
func (n *nfsFile) explainStorageFailure(err error) error {
	if errors.Is(err, syscall.ESTALE) {
		return errors.Wrap(ErrStorageUnavailable, err.Error())
	}

	if mountErr := n.checkMount(); mountErr != nil {
		return mountErr
	}

	return err
}

func (n *nfsFile) checkMount() error {
	exists, err := nfs.IsMountExist(n.nfsServerPath, n.path)
	if err != nil {
		return errors.Wrapf(ErrStorageUnavailable, "failed to check NFS mount %s at %s: %v", n.nfsServerPath, n.path, err)
	}

	if !exists {
		return errors.Wrapf(ErrStorageUnavailable, "NFS mount %s at %s is no longer present", n.nfsServerPath, n.path)
	}

	return nil
}

func (n *nfsFile) HealthyCheck() error {
	exists, err := nfs.IsMountExist(n.nfsServerPath, n.path)
	if err != nil {
		return errors.Wrapf(err, "failed to check NFS mount %s to %s", n.nfsServerPath, n.path)
	}

	if !exists {
		return errors.Errorf("NFS mount %s to %s does not exist", n.nfsServerPath, n.path)
	}

	if _, err := bentoml.ListModelsWithTimeout(n.path, NFSHealthCheckTimeout); err != nil {
		return errors.Wrapf(err, "failed to list models at NFS path %s", n.path)
	}

	return nil
}

func (n *nfsFile) EnsureInbox() error {
	return bentoml.EnsureInbox(n.path)
}

func (n *nfsFile) CleanupInbox(now time.Time) error {
	return bentoml.CleanupResidue(n.path, now)
}

func (n *nfsFile) ListInbox(ctx context.Context) ([]bentoml.InboxEntry, error) {
	if err := n.checkMount(); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, bentoml.ListTimeout)
	defer cancel()

	entries, err := bentoml.ListInbox(ctx, n.path)
	if err != nil {
		return nil, n.explainStorageFailure(err)
	}

	return entries, nil
}

func (n *nfsFile) ImportFromInbox(ctx context.Context, dir, name, version string, force bool) (*v1.ModelVersion, []bentoml.Problem, error) {
	if err := n.checkMount(); err != nil {
		return nil, nil, err
	}

	result, err := bentoml.ImportInbox(ctx, n.path, dir, name, version, force)
	if err != nil {
		return nil, nil, n.explainStorageFailure(err)
	}

	return modelVersionFromYAML(result.Model), result.Warnings, nil
}

// UploadRoot refuses a vanished mount: writing under it would land on the
// mount point's own directory and be lost from the registry.
func (n *nfsFile) UploadRoot() (string, error) {
	if err := n.checkMount(); err != nil {
		return "", err
	}

	return n.path, nil
}

// CleanupUploads leaves publish residue to CleanupInbox, which runs on the
// same pass.
func (n *nfsFile) CleanupUploads(now time.Time, idleAfter time.Duration) error {
	if err := n.checkMount(); err != nil {
		return err
	}

	return bentoml.CleanupUploadSessions(n.path, now, idleAfter)
}

func (n *nfsFile) GetNFSVersion() (string, error) {
	return nfs.GetNFSVersion(n.nfsServerPath, n.path)
}

func newFileBased(registry *v1.ModelRegistry) (ModelRegistry, error) {
	modelRegistryURL, err := url.Parse(registry.Spec.Url)
	if err != nil {
		return nil, err
	}

	switch modelRegistryURL.Scheme {
	case string(v1.BentoMLModelRegistryConnectTypeFile):
		if modelRegistryURL.Path == "" {
			return nil, errors.New("file path is required for file-based model registry")
		}

		return &localFile{
			bentomlStore: bentomlStore{path: modelRegistryURL.Path},
		}, nil
	case string(v1.BentoMLModelRegistryConnectTypeNFS):
		if modelRegistryURL.Host == "" || modelRegistryURL.Path == "" {
			return nil, errors.New("both NFS server and path are required for NFS-based model registry")
		}

		return &nfsFile{
			bentomlStore:  bentomlStore{path: filepath.Join("/mnt", registry.Key())},
			nfsServerPath: modelRegistryURL.Host + modelRegistryURL.Path,
		}, nil
	default:
		return nil, errors.New("unsupported model registry protocol: " + modelRegistryURL.Scheme)
	}
}
