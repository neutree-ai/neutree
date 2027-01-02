package logsink

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
)

func TestFileSyncer(t *testing.T) {
	dir := t.TempDir()
	s := NewFileSyncer(dir)
	ctx := context.Background()
	path := filepath.Join(dir, ConfigDirName, ConfigFileName)

	for _, content := range []string{"# content-hash: 1\nsinks: {}\n", "# content-hash: 2\nsinks: {}\n"} {
		written, err := s.Sync(ctx, &Rendered{Content: []byte(content)})
		require.NoError(t, err)
		assert.True(t, written)

		got, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, content, string(got))

		before, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), before.Mode().Perm(), "the config holds credentials")

		// Same content: nothing is touched.
		written, err = s.Sync(ctx, &Rendered{Content: []byte(content)})
		require.NoError(t, err)
		assert.False(t, written)

		after, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, before.ModTime(), after.ModTime())
	}

	entries, err := os.ReadDir(filepath.Dir(path))
	require.NoError(t, err)
	assert.Len(t, entries, 1, "no temp file is left")
}

// The files of a release before the Vector upgrade go away even when the config
// itself is up to date, as after a rollback and a second upgrade.
func TestFileSyncer_RemovesOlderReleaseFiles(t *testing.T) {
	dir := t.TempDir()
	s := NewFileSyncer(dir)
	config := filepath.Join(dir, ConfigFileName)
	secrets := filepath.Join(dir, legacySecretsDirName)

	for _, wantWritten := range []bool{true, false} {
		require.NoError(t, os.WriteFile(config, []byte("old"), 0o600))
		require.NoError(t, os.MkdirAll(secrets, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(secrets, "token.a"), []byte(`"t"`), 0o600))

		written, err := s.Sync(context.Background(), &Rendered{Content: []byte("new")})
		require.NoError(t, err)
		assert.Equal(t, wantWritten, written)
		assert.NoFileExists(t, config)
		assert.NoDirExists(t, secrets)
	}
}

func TestKubernetesSyncer(t *testing.T) {
	ctx := context.Background()
	older := []runtime.Object{
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cm", Namespace: "ns"}, Data: map[string]string{ConfigFileName: "old"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "sec", Namespace: "ns"}, Data: map[string][]byte{"token.a": []byte(`"t"`)}},
	}

	for name, objects := range map[string][]runtime.Object{"fresh install": nil, "older release": older} {
		t.Run(name, func(t *testing.T) {
			client := fake.NewSimpleClientset(objects...)
			s := NewKubernetesSyncer(client, "ns", "sec", "cm")

			for _, content := range []string{"c1", "c2"} {
				written, err := s.Sync(ctx, &Rendered{Content: []byte(content)})
				require.NoError(t, err)
				assert.True(t, written)

				sec, err := client.CoreV1().Secrets("ns").Get(ctx, "sec", metav1.GetOptions{})
				require.NoError(t, err)
				assert.Equal(t, map[string][]byte{ConfigFileName: []byte(content)}, sec.Data)

				written, err = s.Sync(ctx, &Rendered{Content: []byte(content)})
				require.NoError(t, err)
				assert.False(t, written)
			}

			_, err := client.CoreV1().ConfigMaps("ns").Get(ctx, "cm", metav1.GetOptions{})
			assert.True(t, apierrors.IsNotFound(err))
		})
	}
}

func TestSyncers_RetryMarker(t *testing.T) {
	ctx := context.Background()
	base := &Rendered{Content: []byte("# Managed\n# content-hash: 1\nsinks: {}\n")}

	file := NewFileSyncer(t.TempDir())
	client := fake.NewSimpleClientset()
	syncers := map[string]Syncer{"file": file, "kubernetes": NewKubernetesSyncer(client, "ns", "sec", "cm")}

	for name, s := range syncers {
		t.Run(name, func(t *testing.T) {
			written, err := s.Sync(ctx, base)
			require.NoError(t, err)
			assert.True(t, written)

			// A retry rewrites the same config, every attempt.
			for _, marker := range []string{"a", "b"} {
				written, err = s.Sync(ctx, base.WithRetry(marker))
				require.NoError(t, err)
				assert.True(t, written, marker)
			}

			written, err = s.Sync(ctx, base.WithRetry("b"))
			require.NoError(t, err)
			assert.False(t, written, "the same attempt is not written twice")

			// The unmarked config (e.g. after a restart) does not rewrite a marked copy.
			written, err = s.Sync(ctx, base)
			require.NoError(t, err)
			assert.False(t, written)
		})
	}

	got, err := os.ReadFile(filepath.Join(file.dir, ConfigDirName, ConfigFileName))
	require.NoError(t, err)
	assert.Equal(t, string(base.WithRetry("b").Content), string(got))
}
