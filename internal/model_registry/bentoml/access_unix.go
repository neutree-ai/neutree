//go:build unix

package bentoml

import "golang.org/x/sys/unix"

// writable asks the kernel, and through it the NFS server (ACCESS), whether
// this process may write path.
func writable(path string) bool {
	return unix.Access(path, unix.W_OK) == nil
}
