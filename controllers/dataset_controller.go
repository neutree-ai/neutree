package controllers

import (
	"reflect"
	"strings"

	"github.com/pkg/errors"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/dataset/builtin"
	"github.com/neutree-ai/neutree/internal/registry"
	"github.com/neutree-ai/neutree/pkg/scheme"
	"github.com/neutree-ai/neutree/pkg/storage"
)

type DatasetController struct {
	storage        storage.Storage
	imageService   registry.ImageService
	apiExternalURL string
	syncHandler    func(dataset *v1.Dataset) error
}

type DatasetControllerOption struct {
	Storage      storage.Storage
	ImageService registry.ImageService
	// APIExternalURL is where build jobs reach neutree-api.
	APIExternalURL string
}

func NewDatasetController(option *DatasetControllerOption) (*DatasetController, error) {
	c := &DatasetController{
		storage: option.Storage, imageService: option.ImageService,
		apiExternalURL: strings.TrimSuffix(option.APIExternalURL, "/"),
	}

	c.syncHandler = c.sync

	return c, nil
}

// NewDatasetReader returns a reader that lists only the datasets with work left.
func NewDatasetReader(s storage.ObjectStorage, sch *scheme.Scheme) ObjectReader {
	return newUnfinishedReader(s, sch, &v1.Dataset{}, func(dataset *v1.Dataset) bool {
		return datasetFinished(dataset.Status)
	})
}

// datasetFinished reports whether the phase is final and no build job is left
// to remove. Only a Ready dataset removes its job; a failed job stays for its
// logs.
func datasetFinished(status *v1.DatasetStatus) bool {
	return status != nil && status.Phase.IsTerminal() &&
		(status.Phase != v1.DatasetPhaseREADY || status.JobID == 0)
}

func (c *DatasetController) Reconcile(obj interface{}) error {
	dataset, ok := obj.(*v1.Dataset)
	if !ok {
		return errors.New("failed to assert obj to *v1.Dataset")
	}

	klog.V(4).Info("Reconcile dataset " + dataset.Metadata.WorkspaceName())

	return c.syncHandler(dataset)
}

func (c *DatasetController) sync(dataset *v1.Dataset) error {
	if dataset.Metadata == nil || dataset.Spec == nil {
		return nil
	}

	if dataset.Metadata.DeletionTimestamp != "" {
		return c.handleDeletion(dataset)
	}

	status := baseDatasetStatus(dataset)

	if status.Phase.IsTerminal() {
		return c.cleanUpBuild(dataset, status)
	}

	if dataset.Spec.SourceType == v1.DatasetSourceBuiltin {
		return c.syncBuiltin(dataset, status)
	}

	return c.syncBuild(dataset, status)
}

func (c *DatasetController) syncBuiltin(dataset *v1.Dataset, status *v1.DatasetStatus) error {
	entry, err := builtin.Get(dataset.Metadata.Name)
	if err != nil {
		return err
	}

	// A newer control plane created the row, and this one was rolled back.
	if entry == nil {
		return c.reportTransient(dataset, status, errors.Errorf("this version has no built-in dataset %s", dataset.Metadata.Name))
	}

	status.Phase = v1.DatasetPhaseREADY
	status.ErrorMessage = ""
	status.ContentSHA256 = entry.ContentSHA256
	status.ContentSize = entry.ContentSize
	status.Summary = &entry.Summary

	return c.updateStatus(dataset, status)
}

func (c *DatasetController) handleDeletion(dataset *v1.Dataset) error {
	status := baseDatasetStatus(dataset)

	if status.Phase == v1.DatasetPhaseDELETED {
		klog.Infof("Dataset %s already marked as deleted, removing from DB", dataset.Metadata.WorkspaceName())

		err := c.storage.DeleteDataset(dataset.GetID())
		if err != nil && !errors.Is(err, storage.ErrResourceNotFound) {
			return errors.Wrapf(err, "failed to delete dataset %s from DB", dataset.Metadata.WorkspaceName())
		}

		return nil
	}

	klog.Infof("Deleting dataset %s", dataset.Metadata.WorkspaceName())

	if err := c.releaseJob(dataset, status); err != nil {
		return err
	}

	status.Phase = v1.DatasetPhaseDELETED

	return c.updateStatus(dataset, status)
}

// reportTransient shows a retryable problem to the user and returns it so the
// next sync tries again. The phase is not changed.
func (c *DatasetController) reportTransient(dataset *v1.Dataset, status *v1.DatasetStatus, err error) error {
	status.ErrorMessage = FormatErrorForStatus(err)

	if updateErr := c.updateStatus(dataset, status); updateErr != nil {
		klog.Errorf("failed to update dataset %s status: %v", dataset.Metadata.WorkspaceName(), updateErr)
	}

	return err
}

// baseDatasetStatus copies the stored status. status is a composite column
// that every write replaces, so a write has to carry all of it.
func baseDatasetStatus(dataset *v1.Dataset) *v1.DatasetStatus {
	status := &v1.DatasetStatus{}
	if dataset.Status != nil {
		*status = *dataset.Status
	}

	if status.Phase == "" {
		status.Phase = v1.DatasetPhasePENDING
	}

	return status
}

func (c *DatasetController) updateStatus(dataset *v1.Dataset, status *v1.DatasetStatus) error {
	if dataset.Status != nil && reflect.DeepEqual(dataset.Status, status) {
		return nil
	}

	if dataset.Status == nil || dataset.Status.Phase != status.Phase {
		status.LastTransitionTime = FormatStatusTime()
	}

	if err := c.storage.UpdateDataset(dataset.GetID(), &v1.Dataset{Status: status}); err != nil {
		return errors.Wrapf(err, "failed to update dataset %s status", dataset.Metadata.WorkspaceName())
	}

	return nil
}
