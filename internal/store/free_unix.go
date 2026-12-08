//go:build unix

package store

import "syscall"

// FreeBytes returns the bytes an unprivileged writer can still allocate on
// the filesystem that holds path.
func FreeBytes(path string) (uint64, error) {
	free, _, err := Space(path)
	return free, err
}

// Space returns the bytes an unprivileged writer can still allocate on the
// filesystem that holds path, and the filesystem's size.
func Space(path string) (free, total uint64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	// Bavail is what a non-root process may use; Bsize is the unit it counts in.
	return uint64(st.Bavail) * uint64(st.Bsize), uint64(st.Blocks) * uint64(st.Bsize), nil //nolint:unconvert // field types differ per OS
}
