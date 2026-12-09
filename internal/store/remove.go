package store

import (
	"log/slog"
	"os"
)

// RemoveFiles deletes the segment files at paths. A file already gone is not
// an error; any other failure is skipped, and one warning per call says how
// many failed and what the first failure was. Each file it removes is
// reported to lost (which may be nil) with the size it had, so that the
// channel's disk figure follows; a file whose size cannot be read is still
// removed, and just not reported.
func RemoveFiles(paths []string, lost func(size int64)) {
	failed := 0
	var firstPath string
	var firstErr error
	for _, path := range paths {
		var size int64
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
			size = info.Size()
		}
		err := os.Remove(path)
		if err != nil && !os.IsNotExist(err) {
			if failed == 0 {
				firstPath, firstErr = path, err
			}
			failed++
			continue
		}
		if err == nil && size > 0 && lost != nil {
			lost(size)
		}
	}
	if failed > 0 {
		slog.Warn("cleanup: failed to remove expired segments",
			"failed", failed, "path", firstPath, "err", firstErr)
	}
}
