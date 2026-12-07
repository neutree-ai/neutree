package options

import (
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
)

func inCluster() (*rest.Config, error) { return &rest.Config{Host: "https://127.0.0.1:6443"}, nil }

func TestNewLeaseClient(t *testing.T) {
	t.Run("outside kubernetes", func(t *testing.T) {
		t.Setenv("POD_NAMESPACE", "")

		c, err := newLeaseClient(func() (*rest.Config, error) { return nil, rest.ErrNotInCluster })
		require.NoError(t, err)
		require.NotNil(t, c)
	})

	t.Run("in kubernetes with POD_NAMESPACE", func(t *testing.T) {
		t.Setenv("POD_NAMESPACE", "neutree-ns")

		c, err := newLeaseClient(inCluster)
		require.NoError(t, err)
		require.NotNil(t, c)
	})

	t.Run("in kubernetes without a namespace fails", func(t *testing.T) {
		if _, err := os.Stat("/var/run/secrets/kubernetes.io/serviceaccount/namespace"); err == nil {
			t.Skip("running in a pod: the service account namespace is known")
		}

		t.Setenv("POD_NAMESPACE", "")

		_, err := newLeaseClient(inCluster)
		require.ErrorContains(t, err, "POD_NAMESPACE")
	})

	t.Run("broken in-cluster config fails", func(t *testing.T) {
		_, err := newLeaseClient(func() (*rest.Config, error) { return nil, errors.New("bad token") })
		require.ErrorContains(t, err, "bad token")
	})
}
