package options

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGrafanaAccessOptions(t *testing.T) {
	for _, tc := range []struct {
		name, url string
		wantErr   bool
	}{
		{name: "disabled"},
		{name: "invalid upstream", url: "file:///etc/grafana", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := NewExternalOptions()
			opts.GrafanaURL = tc.url
			assert.Equal(t, tc.wantErr, opts.Validate() != nil)
		})
	}
}
