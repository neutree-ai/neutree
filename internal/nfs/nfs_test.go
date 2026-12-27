package nfs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	kmount "k8s.io/utils/mount"
)

const testNFSDevice = "nfs.example.internal:/exports/models"

type failingMounter struct {
	kmount.Interface
	err error
}

func (m *failingMounter) Mount(source, target, fstype string, options []string) error {
	return m.err
}

type listFailingMounter struct {
	kmount.Interface
	err error
}

func (m *listFailingMounter) List() ([]kmount.MountPoint, error) {
	return nil, m.err
}

func useMountInterface(t *testing.T, mounter kmount.Interface) {
	t.Helper()

	original := mountInterface
	mountInterface = mounter
	t.Cleanup(func() {
		mountInterface = original
	})
}

func TestMountNFS(t *testing.T) {
	tests := []struct {
		name       string
		targetKind string
		mounter    func() kmount.Interface
		wantErr    string
		wantMount  bool
	}{
		{
			name:       "existing expected mount with readable directory is idempotent",
			targetKind: "directory",
			mounter:    func() kmount.Interface { return kmount.NewFakeMounter(nil) },
		},
		{
			name:       "missing expected mount is created",
			targetKind: "directory",
			mounter:    func() kmount.Interface { return kmount.NewFakeMounter(nil) },
			wantMount:  true,
		},
		{
			name:       "mount failure is returned",
			targetKind: "missing",
			mounter: func() kmount.Interface {
				return &failingMounter{
					Interface: kmount.NewFakeMounter(nil),
					err:       errors.New("mount failed"),
				}
			},
			wantErr:   "failed to mount nfs",
			wantMount: true,
		},
		{
			name:       "existing expected mount with unreadable target is idempotent",
			targetKind: "file",
			mounter:    func() kmount.Interface { return kmount.NewFakeMounter(nil) },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			baseDir := t.TempDir()
			target := filepath.Join(baseDir, "registry")

			switch tt.targetKind {
			case "directory":
				require.NoError(t, os.Mkdir(target, 0o755))
			case "file":
				require.NoError(t, os.WriteFile(target, nil, 0o644))
			}

			mounter := tt.mounter()
			if tt.targetKind != "missing" {
				fakeMounter, ok := mounter.(*kmount.FakeMounter)
				if ok && tt.name != "missing expected mount is created" {
					fakeMounter.MountPoints = []kmount.MountPoint{{
						Device: testNFSDevice,
						Path:   target,
						Type:   "nfs",
					}}
				}
			}

			useMountInterface(t, mounter)
			err := MountNFS(testNFSDevice, target)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}

			if fakeMounter, ok := mounter.(*kmount.FakeMounter); ok {
				mountActions := fakeMounter.GetLog()
				if tt.wantMount {
					expectedTarget, err := filepath.EvalSymlinks(target)
					if err != nil {
						expectedTarget = target
					}

					require.Len(t, mountActions, 1)
					require.Equal(t, testNFSDevice, mountActions[0].Source)
					require.Equal(t, expectedTarget, mountActions[0].Target)
				} else {
					require.Empty(t, mountActions)
				}
			}
		})
	}
}

func TestMountNFSCreatesTraversableTarget(t *testing.T) {
	target := filepath.Join(t.TempDir(), "registry")
	mounter := kmount.NewFakeMounter(nil)
	useMountInterface(t, mounter)

	require.NoError(t, MountNFS(testNFSDevice, target))

	info, err := os.Stat(target)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o755), info.Mode().Perm())
}

// Another client's new files must be visible within seconds, so the mount must
// not cache negative lookups or keep directory attributes for long.
func TestMountNFSDisablesNegativeLookupCaching(t *testing.T) {
	target := filepath.Join(t.TempDir(), "registry")
	mounter := kmount.NewFakeMounter(nil)
	useMountInterface(t, mounter)

	require.NoError(t, MountNFS(testNFSDevice, target))
	require.Len(t, mounter.MountPoints, 1)
	require.Subset(t, mounter.MountPoints[0].Opts,
		[]string{"lookupcache=positive", "acdirmin=1", "acdirmax=3"})
	require.NotContains(t, mounter.MountPoints[0].Opts, "noac")
}

func TestIsMountExistRequiresMatchingSourceAndTarget(t *testing.T) {
	target := filepath.Join(t.TempDir(), "registry")
	useMountInterface(t, kmount.NewFakeMounter([]kmount.MountPoint{{
		Device: "other-nfs.example.internal:/exports/models",
		Path:   target,
		Type:   "nfs",
	}}))

	exists, err := IsMountExist(testNFSDevice, target)
	require.NoError(t, err)
	require.False(t, exists)
}

func TestMountNFSRejectsTargetMountedFromUnexpectedSource(t *testing.T) {
	target := filepath.Join(t.TempDir(), "registry")
	require.NoError(t, os.Mkdir(target, 0o755))

	const unexpectedDevice = "other-nfs.example.internal:/exports/models"
	mounter := kmount.NewFakeMounter([]kmount.MountPoint{{
		Device: unexpectedDevice,
		Path:   target,
		Type:   "nfs",
	}})
	useMountInterface(t, mounter)

	err := MountNFS(testNFSDevice, target)
	require.ErrorContains(t, err, target)
	require.ErrorContains(t, err, unexpectedDevice)
	require.Empty(t, mounter.GetLog())
}

func TestMountNFSIncludesTargetWhenMountListingFails(t *testing.T) {
	target := filepath.Join(t.TempDir(), "registry")
	useMountInterface(t, &listFailingMounter{
		Interface: kmount.NewFakeMounter(nil),
		err:       errors.New("mount list failed"),
	})

	err := MountNFS(testNFSDevice, target)
	require.ErrorContains(t, err, target)
	require.ErrorContains(t, err, "mount list failed")
}
