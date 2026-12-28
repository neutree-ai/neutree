// Package builtin lists the datasets every workspace gets. The contents are in
// the content subpackage, which only neutree-api imports.
package builtin

import (
	_ "embed"
	"encoding/json"
	"sync"

	"github.com/pkg/errors"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

// catalog.json is generated together with the contents. A released dataset is
// never changed or removed; new content gets a new name.
//
//go:embed catalog.json
var catalogJSON []byte

type Dataset struct {
	Name          string            `json:"name"`
	DisplayName   string            `json:"display_name"`
	Description   string            `json:"description"`
	ContentSHA256 string            `json:"content_sha256"`
	ContentSize   int64             `json:"content_size"`
	Source        string            `json:"source"`
	License       string            `json:"license"`
	Summary       v1.DatasetSummary `json:"summary"`
}

var load = sync.OnceValues(func() ([]Dataset, error) {
	var datasets []Dataset
	if err := json.Unmarshal(catalogJSON, &datasets); err != nil {
		return nil, errors.Wrap(err, "invalid built-in dataset catalog")
	}

	return datasets, nil
})

// List returns the built-in datasets.
func List() ([]Dataset, error) {
	return load()
}

// Get returns nil when there is no built-in dataset with this name.
func Get(name string) (*Dataset, error) {
	datasets, err := load()
	if err != nil {
		return nil, err
	}

	for i := range datasets {
		if datasets[i].Name == name {
			return &datasets[i], nil
		}
	}

	return nil, nil
}
