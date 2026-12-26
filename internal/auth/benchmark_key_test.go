package auth

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBenchmarkGatewayKey(t *testing.T) {
	key, err := BenchmarkGatewayKey("secret", 5, 42)
	require.NoError(t, err)
	// Computed with openssl. The control
	// plane components have to agree on the key.
	assert.Equal(t, "bench_9c927f5e2336b312a217f364352be4280ef8565c44301fd279e6fb20cebcdfe7", key)

	for _, other := range []struct {
		secret         string
		benchmark, job int
	}{{"secret", 5, 43}, {"secret", 6, 42}, {"secret", 54, 2}, {"other", 5, 42}} {
		different, err := BenchmarkGatewayKey(other.secret, other.benchmark, other.job)
		require.NoError(t, err)
		assert.NotEqual(t, key, different)
	}

	for _, invalid := range []struct {
		secret         string
		benchmark, job int
	}{{"", 5, 42}, {"secret", 0, 42}, {"secret", 5, 0}} {
		_, err := BenchmarkGatewayKey(invalid.secret, invalid.benchmark, invalid.job)
		assert.Error(t, err)
	}
}
