package store

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRemoveTempFilesRemovesOnlyRegularTempFilesOfOneDirectory(t *testing.T) {
	dir := t.TempDir()
	touch := func(p string) {
		t.Helper()
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gone := []string{filepath.Join(dir, ".tmp-abc"), filepath.Join(dir, ".tmp-")}
	stay := []string{
		filepath.Join(dir, "1.m4s"), filepath.Join(dir, "init.mp4"), filepath.Join(dir, "segments.jsonl"),
		filepath.Join(dir, "x.tmp-1"), filepath.Join(dir, "tmp-1"),
		filepath.Join(dir, ".tmp-dir", "inner"), filepath.Join(dir, "sub", ".tmp-deep"),
	}
	for _, p := range append(append([]string{}, gone...), stay...) {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		touch(p)
	}
	if err := os.Symlink(filepath.Join(dir, "1.m4s"), filepath.Join(dir, ".tmp-link")); err != nil {
		t.Fatal(err)
	}
	stay = append(stay, filepath.Join(dir, ".tmp-link"))

	if err := RemoveTempFiles(dir); err != nil {
		t.Fatal(err)
	}
	for _, p := range gone {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("%s stayed: %v", p, err)
		}
	}
	for _, p := range stay {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s was removed: %v", p, err)
		}
	}
	if err := RemoveTempFiles(filepath.Join(dir, "nonexistent")); err != nil {
		t.Errorf("a missing directory: %v", err)
	}
}
