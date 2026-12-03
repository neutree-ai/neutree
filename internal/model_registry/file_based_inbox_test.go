package model_registry

import (
	"io/fs"
	"syscall"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
)

// A revoked export leaves the mount listed but answers ESTALE; that is the
// storage being unavailable, not a server fault.
func TestNFSReportsStaleHandleAsUnavailable(t *testing.T) {
	n := &nfsFile{}
	err := n.explainStorageFailure(errors.Wrap(&fs.PathError{Op: "open", Path: "/mnt/x/inbox", Err: syscall.ESTALE}, "list"))

	assert.ErrorIs(t, err, ErrStorageUnavailable)
}
