package logsink

import (
	"context"
	"os"
	"path/filepath"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

// Syncer delivers a rendered config to where Vector reads it.
type Syncer interface {
	// Sync reports whether anything was written.
	Sync(ctx context.Context, r *Rendered) (bool, error)
}

// FileSyncer writes into the directory bind mounted as Vector's /etc/vector.
type FileSyncer struct {
	dir string
}

func NewFileSyncer(dir string) *FileSyncer {
	return &FileSyncer{dir: dir}
}

func (s *FileSyncer) Sync(_ context.Context, r *Rendered) (bool, error) {
	// Older releases keep an incompatible config and its credentials here. They
	// rewrite both only when the config is missing or differs, so a leftover
	// would also break a rollback.
	for _, name := range []string{ConfigFileName, legacySecretsDirName} {
		if err := os.RemoveAll(filepath.Join(s.dir, name)); err != nil {
			return false, errors.Wrapf(err, "failed to remove %s of an older release", name)
		}
	}

	configPath := filepath.Join(s.dir, ConfigDirName, ConfigFileName)

	current, err := os.ReadFile(configPath)
	if err != nil && !os.IsNotExist(err) {
		return false, errors.Wrapf(err, "failed to read %s", configPath)
	}

	if err == nil && UpToDate(current, r.Content) {
		return false, nil
	}

	if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
		return false, errors.Wrapf(err, "failed to create %s", filepath.Dir(configPath))
	}

	// The temp name has no config extension, so Vector never loads a partial file.
	if err := writeAtomic(configPath, r.Content, 0o600); err != nil {
		return false, err
	}

	return true, nil
}

func writeAtomic(path string, data []byte, perm os.FileMode) error {
	tmp := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".tmp")

	if err := os.WriteFile(tmp, data, perm); err != nil {
		return errors.Wrapf(err, "failed to write %s", tmp)
	}

	// WriteFile keeps the mode of an existing file.
	if err := os.Chmod(tmp, perm); err != nil {
		return errors.Wrapf(err, "failed to chmod %s", tmp)
	}

	if err := os.Rename(tmp, path); err != nil {
		return errors.Wrapf(err, "failed to rename %s", tmp)
	}

	return nil
}

// KubernetesSyncer keeps the config in a Secret that the Vector pod mounts.
type KubernetesSyncer struct {
	client          kubernetes.Interface
	namespace       string
	secretName      string
	legacyConfigMap string
}

// NewKubernetesSyncer also takes the ConfigMap older releases keep the config in, to remove it.
func NewKubernetesSyncer(client kubernetes.Interface, namespace, secretName, legacyConfigMap string) *KubernetesSyncer {
	return &KubernetesSyncer{client: client, namespace: namespace, secretName: secretName, legacyConfigMap: legacyConfigMap}
}

func (s *KubernetesSyncer) Sync(ctx context.Context, r *Rendered) (bool, error) {
	// A leftover would make Vector fail to start after a rollback: the
	// credentials it references are gone from the Secret.
	err := s.client.CoreV1().ConfigMaps(s.namespace).Delete(ctx, s.legacyConfigMap, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return false, errors.Wrapf(err, "failed to delete configmap %s of an older release", s.legacyConfigMap)
	}

	data := map[string][]byte{ConfigFileName: r.Content}
	secrets := s.client.CoreV1().Secrets(s.namespace)

	existing, err := secrets.Get(ctx, s.secretName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = secrets.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name: s.secretName, Namespace: s.namespace,
				Labels: map[string]string{v1.LabelManagedBy: v1.LabelManagedByValue},
			},
			Type: corev1.SecretTypeOpaque,
			Data: data,
		}, metav1.CreateOptions{})
		if err != nil {
			return false, errors.Wrapf(err, "failed to create secret %s", s.secretName)
		}

		return true, nil
	}

	if err != nil {
		return false, errors.Wrapf(err, "failed to get secret %s", s.secretName)
	}

	// The length check replaces the credentials an older release keeps in this Secret.
	if len(existing.Data) == 1 && UpToDate(existing.Data[ConfigFileName], r.Content) {
		return false, nil
	}

	existing.Data = data
	if _, err = secrets.Update(ctx, existing, metav1.UpdateOptions{}); err != nil {
		return false, errors.Wrapf(err, "failed to update secret %s", s.secretName)
	}

	return true, nil
}
