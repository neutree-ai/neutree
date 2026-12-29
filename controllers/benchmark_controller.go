package controllers

import (
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/gateway"
	"github.com/neutree-ai/neutree/internal/registry"
	"github.com/neutree-ai/neutree/pkg/scheme"
	"github.com/neutree-ai/neutree/pkg/storage"
)

type BenchmarkController struct {
	storage        storage.Storage
	imageService   registry.ImageService
	gw             gateway.Gateway
	jwtSecret      string
	apiExternalURL string
	syncHandler    func(benchmark *v1.Benchmark) error
	now            func() time.Time
	// stopping maps the ID of a benchmark to when it began to wait for its job
	// to stop.
	stopping sync.Map
}

type BenchmarkControllerOption struct {
	Storage      storage.Storage
	ImageService registry.ImageService
	Gw           gateway.Gateway
	// JwtSecret is the secret of neutree-api; both derive the gateway key from it.
	JwtSecret string
	// APIExternalURL is where benchmark jobs reach neutree-api.
	APIExternalURL string
}

func NewBenchmarkController(option *BenchmarkControllerOption) (*BenchmarkController, error) {
	c := &BenchmarkController{
		storage:        option.Storage,
		imageService:   option.ImageService,
		gw:             option.Gw,
		jwtSecret:      option.JwtSecret,
		apiExternalURL: strings.TrimSuffix(option.APIExternalURL, "/"),
		now:            time.Now,
	}

	c.syncHandler = c.sync

	return c, nil
}

// NewBenchmarkReader returns a reader that lists only the benchmarks with work
// left.
func NewBenchmarkReader(s storage.ObjectStorage, sch *scheme.Scheme) ObjectReader {
	return newUnfinishedReader(s, sch, &v1.Benchmark{}, func(benchmark *v1.Benchmark) bool {
		return benchmarkFinished(benchmark.Status)
	})
}

// benchmarkFinished reports whether the phase is final and no job is left to
// remove. Only a successful benchmark removes its job; a failed job stays for
// its logs. The gateway identity is gone before a final phase is stored.
func benchmarkFinished(status *v1.BenchmarkStatus) bool {
	return status != nil && status.Phase.IsTerminal() &&
		(status.Phase != v1.BenchmarkPhaseSUCCEEDED || status.JobID == 0)
}

func (c *BenchmarkController) Reconcile(obj interface{}) error {
	benchmark, ok := obj.(*v1.Benchmark)
	if !ok {
		return errors.New("failed to assert obj to *v1.Benchmark")
	}

	klog.V(4).Info("Reconcile benchmark " + benchmark.Metadata.WorkspaceName())

	return c.syncHandler(benchmark)
}

func (c *BenchmarkController) sync(benchmark *v1.Benchmark) error {
	if benchmark.Metadata == nil || benchmark.Spec == nil {
		return nil
	}

	status := baseBenchmarkStatus(benchmark)

	switch {
	case benchmark.Metadata.DeletionTimestamp != "":
		return c.handleDeletion(benchmark, status)
	case status.Phase.IsTerminal():
		return c.cleanUp(benchmark, status)
	case benchmark.Spec.Cancel:
		return c.stop(benchmark, status, v1.BenchmarkPhaseCANCELLED)
	case status.JobID == 0:
		return c.start(benchmark, status)
	default:
		return c.track(benchmark, status)
	}
}

func (c *BenchmarkController) handleDeletion(benchmark *v1.Benchmark, status *v1.BenchmarkStatus) error {
	if status.Phase != v1.BenchmarkPhaseDELETED {
		klog.Infof("Deleting benchmark %s", benchmark.Metadata.WorkspaceName())

		return c.stop(benchmark, status, v1.BenchmarkPhaseDELETED)
	}

	klog.Infof("Benchmark %s already marked as deleted, removing from DB", benchmark.Metadata.WorkspaceName())

	err := c.storage.DeleteBenchmark(benchmark.GetID())
	if err != nil && !errors.Is(err, storage.ErrResourceNotFound) {
		return errors.Wrapf(err, "failed to delete benchmark %s from DB", benchmark.Metadata.WorkspaceName())
	}

	return nil
}

// reportTransient shows a retryable problem to the user and returns it so the
// next sync tries again. The phase is not changed.
func (c *BenchmarkController) reportTransient(benchmark *v1.Benchmark, status *v1.BenchmarkStatus, err error) error {
	status.ErrorMessage = FormatErrorForStatus(err)

	if updateErr := c.updateStatus(benchmark, status); updateErr != nil {
		klog.Errorf("failed to update benchmark %s status: %v", benchmark.Metadata.WorkspaceName(), updateErr)
	}

	return err
}

// baseBenchmarkStatus copies the stored status. status is a composite column
// that every write replaces, so a write has to carry all of it.
func baseBenchmarkStatus(benchmark *v1.Benchmark) *v1.BenchmarkStatus {
	status := &v1.BenchmarkStatus{}
	if benchmark.Status != nil {
		*status = *benchmark.Status
	}

	if status.Phase == "" {
		status.Phase = v1.BenchmarkPhasePENDING
	}

	return status
}

func (c *BenchmarkController) updateStatus(benchmark *v1.Benchmark, status *v1.BenchmarkStatus) error {
	if benchmark.Status != nil && reflect.DeepEqual(benchmark.Status, status) {
		return nil
	}

	if benchmark.Status == nil || benchmark.Status.Phase != status.Phase {
		status.LastTransitionTime = FormatStatusTime()
	}

	if err := c.storage.UpdateBenchmark(benchmark.GetID(), &v1.Benchmark{Status: status}); err != nil {
		return errors.Wrapf(err, "failed to update benchmark %s status", benchmark.Metadata.WorkspaceName())
	}

	return nil
}
