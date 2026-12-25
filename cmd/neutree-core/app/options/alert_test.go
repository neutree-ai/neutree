package options

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAlertOptionsValidate(t *testing.T) {
	o := &AlertOptions{ConsoleExternalURL: "https://console.example/"}
	require.NoError(t, o.Validate())
	assert.Equal(t, "https://console.example", o.ConsoleExternalURL, "a trailing slash is trimmed")

	for _, bad := range []string{"console.example", "ftp://console.example", "https://console.example/?a=b", "https://console.example/#x"} {
		assert.Error(t, (&AlertOptions{ConsoleExternalURL: bad}).Validate(), bad)
	}

	assert.NoError(t, (&AlertOptions{}).Validate())
}
