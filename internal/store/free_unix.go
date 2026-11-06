//go:build unix

package store

import "syscall"

// FreeBytes returns the bytes an unprivileged writer can still allocate on
// the filesystem that holds path.
func FreeBytes(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	// Bavail is what a non-root process may use; Bsize is the unit it counts in.
	return uint64(st.Bavail) * uint64(st.Bsize), nil //nolint:unconvert // field types differ per OS
}
