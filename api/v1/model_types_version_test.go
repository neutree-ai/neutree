package v1

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestValidateModelVersion(t *testing.T) {
	for _, bad := range []string{"", " v1", "latest", "Latest", "../x", "..", ".", "a/b", `a\b`, "v1/..", "a:b"} {
		assert.Error(t, ValidateModelVersion(bad), bad)
	}

	for _, good := range []string{"v1", "1.0.0", "abcdefghij234567", "v1_rc.2"} {
		assert.NoError(t, ValidateModelVersion(good), good)
	}
}
