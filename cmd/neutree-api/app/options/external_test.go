package options

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGrafanaAccessOptions(t *testing.T) {
	assert.NoError(t, NewExternalOptions().Validate())
	opts := NewExternalOptions()
	opts.GrafanaURL = "file:///etc/grafana"
	assert.Error(t, opts.Validate())
}
