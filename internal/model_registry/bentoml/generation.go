package bentoml

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"k8s.io/klog/v2"
)

// generationFile changes on every publish and delete. The registry controller
// compares it with the value its stats were measured at, so a change shows up
// on the next reconcile instead of after the stats go stale. It lives on the
// store because publishes come from the API server, other replicas and the CLI.
var generationFile = filepath.Join(".neutree", "generation")

// MarkStoreChanged records that the store's content changed. Best effort: a
// failure only delays the stats until they go stale on their own.
func MarkStoreChanged(homePath string) {
	path := filepath.Join(homePath, generationFile)

	err := os.MkdirAll(filepath.Dir(path), 0o755)
	if err == nil {
		err = writeFileAtomic(path, []byte(uuid.NewString()))
	}

	if err != nil {
		klog.Warningf("failed to mark model store %s as changed: %v", homePath, err)
	}
}

// StoreGeneration returns the current generation, "" when nothing has marked
// the store yet.
func StoreGeneration(homePath string) (string, error) {
	data, err := os.ReadFile(filepath.Join(homePath, generationFile))
	if os.IsNotExist(err) {
		return "", nil
	}

	return strings.TrimSpace(string(data)), err
}
