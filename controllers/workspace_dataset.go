package controllers

import (
	"strconv"

	"github.com/pkg/errors"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/pkg/storage"
)

// syncWorkspaceDatasets creates the rows of the built-in datasets that the
// workspace does not have. The dataset controller fills in their status.
func (c *WorkspaceController) syncWorkspaceDatasets(workspace *v1.Workspace) error {
	builtins, err := c.builtinDatasets()
	if err != nil || len(builtins) == 0 {
		return err
	}

	existing, err := c.storage.ListDataset(storage.ListOption{
		Filters: []storage.Filter{
			{Column: "metadata->workspace", Operator: "eq", Value: strconv.Quote(workspace.Metadata.Name)},
		},
	})
	if err != nil {
		return errors.Wrapf(err, "failed to list datasets for workspace %s", workspace.Metadata.Name)
	}

	taken := make(map[string]bool, len(existing))
	for i := range existing {
		taken[existing[i].GetName()] = true
	}

	for _, d := range builtins {
		// Either already created, or a user's own dataset with this name.
		if taken[d.Name] {
			continue
		}

		if err := c.storage.CreateDataset(&v1.Dataset{
			APIVersion: "v1",
			Kind:       "Dataset",
			Metadata:   &v1.Metadata{Workspace: workspace.Metadata.Name, Name: d.Name, DisplayName: d.DisplayName},
			Spec:       &v1.DatasetSpec{SourceType: v1.DatasetSourceBuiltin},
		}); err != nil {
			return errors.Wrapf(err, "failed to create built-in dataset %s/%s", workspace.Metadata.Name, d.Name)
		}
	}

	return nil
}

// deleteBuiltinDatasets removes the built-in datasets of a deleted workspace.
// The API refuses to delete a workspace that has other ones.
func (c *WorkspaceController) deleteBuiltinDatasets(workspace *v1.Workspace) error {
	datasets, err := c.storage.ListDataset(storage.ListOption{
		Filters: []storage.Filter{
			{Column: "metadata->workspace", Operator: "eq", Value: strconv.Quote(workspace.Metadata.Name)},
			{Column: "spec->>source_type", Operator: "eq", Value: v1.DatasetSourceBuiltin},
		},
	})
	if err != nil {
		return errors.Wrapf(err, "failed to list built-in datasets for workspace %s", workspace.Metadata.Name)
	}

	for i := range datasets {
		if err := c.storage.DeleteDataset(datasets[i].GetID()); err != nil {
			return errors.Wrapf(err, "failed to delete built-in dataset %s/%s", workspace.Metadata.Name, datasets[i].GetName())
		}
	}

	return nil
}
