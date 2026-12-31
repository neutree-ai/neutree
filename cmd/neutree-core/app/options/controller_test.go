package options

import (
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
)

func TestBuiltinEngineSyncDefaultAndOverride(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want bool
	}{
		{"enabled by default", nil, true},
		{"explicitly disabled", []string{"--enable-builtin-engines=false"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := NewControllerOptions()
			flags := pflag.NewFlagSet("neutree-core", pflag.ContinueOnError)
			opts.AddFlags(flags)
			require.NoError(t, flags.Parse(tc.args))
			require.Equal(t, tc.want, opts.EnableBuiltinEngines)
		})
	}
}
