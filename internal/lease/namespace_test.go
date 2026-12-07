package lease

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/neutree-ai/neutree/internal/lease/leasetest"
)

func TestResolveNamespace(t *testing.T) {
	saFile := filepath.Join(t.TempDir(), "namespace")
	require.NoError(t, os.WriteFile(saFile, []byte("sa-ns\n"), 0o600))

	t.Setenv("POD_NAMESPACE", "pod-ns")
	require.Equal(t, "explicit", resolveNamespace("explicit", saFile))
	require.Equal(t, "pod-ns", resolveNamespace("", saFile))

	t.Setenv("POD_NAMESPACE", "")
	require.Equal(t, "sa-ns", resolveNamespace("", saFile))
	require.Equal(t, "", resolveNamespace("", filepath.Join(t.TempDir(), "missing")))
}

func TestNewBackend(t *testing.T) {
	inCluster := func() (*rest.Config, error) { return &rest.Config{Host: "https://127.0.0.1:6443"}, nil }

	var got *rest.Config

	newClient := func(cfg *rest.Config) (kubernetes.Interface, error) {
		got = cfg
		return leasetest.NewCASClientset(), nil
	}

	t.Run("outside kubernetes is in-process", func(t *testing.T) {
		b, err := newBackend(func() (*rest.Config, error) { return nil, rest.ErrNotInCluster }, "", newClient)
		require.NoError(t, err)
		require.IsType(t, &InMemory{}, b)
	})

	t.Run("in-cluster config error is fatal", func(t *testing.T) {
		_, err := newBackend(func() (*rest.Config, error) { return nil, errors.New("bad token") }, "ns", newClient)
		require.ErrorContains(t, err, "bad token")
	})

	t.Run("in kubernetes without namespace is fatal", func(t *testing.T) {
		_, err := newBackend(inCluster, "", newClient)
		require.ErrorContains(t, err, "namespace")
	})

	t.Run("in kubernetes uses its own rate limits", func(t *testing.T) {
		b, err := newBackend(inCluster, "ns", newClient)
		require.NoError(t, err)
		require.IsType(t, &Kubernetes{}, b)
		require.Equal(t, float32(clientQPS), got.QPS)
		require.Equal(t, clientBurst, got.Burst)
	})

	t.Run("the clientset applies the rate limits", func(t *testing.T) {
		var qps float32

		_, err := newBackend(inCluster, "ns", func(cfg *rest.Config) (kubernetes.Interface, error) {
			cs, err := kubernetes.NewForConfig(cfg)
			if err == nil {
				qps = cs.CoordinationV1().RESTClient().(*rest.RESTClient).GetRateLimiter().QPS()
			}

			return cs, err
		})
		require.NoError(t, err)
		require.Equal(t, float32(clientQPS), qps)

		b, err := NewBackend(inCluster, "ns")
		require.NoError(t, err)
		require.IsType(t, &Kubernetes{}, b)
	})
}
