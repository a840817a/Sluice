package store

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// RemoveFiles unlinks every file it can, reports the size of each one it
// removed (not one already gone, one it could not remove, or a nil
// callback's), and warns only of a real failure.
func TestRemoveFilesReportsAndWarns(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	dir := t.TempDir()
	big := filepath.Join(dir, "a.ts")
	if err := os.WriteFile(big, make([]byte, 376), 0o644); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty.ts")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// os.Remove cannot remove a directory that is not empty.
	stuck := filepath.Join(dir, "stuck")
	if err := os.MkdirAll(filepath.Join(stuck, "child"), 0o755); err != nil {
		t.Fatal(err)
	}

	var lost []int64
	RemoveFiles([]string{big, filepath.Join(dir, "missing.ts"), stuck, empty}, func(n int64) { lost = append(lost, n) })

	if len(lost) != 1 || lost[0] != 376 {
		t.Errorf("reported losses %v, want [376]", lost)
	}
	for _, p := range []string{big, empty} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s is still there: %v", p, err)
		}
	}
	if _, err := os.Stat(stuck); err != nil {
		t.Errorf("the directory that cannot be removed went missing: %v", err)
	}
	if n := strings.Count(logs.String(), "level=WARN"); n != 1 || !strings.Contains(logs.String(), stuck) {
		t.Errorf("logged %d warnings, want one naming %s:\n%s", n, stuck, logs.String())
	}

	// No callback: the file still goes.
	again := filepath.Join(dir, "b.ts")
	if err := os.WriteFile(again, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	RemoveFiles([]string{again}, nil)
	if _, err := os.Stat(again); !os.IsNotExist(err) {
		t.Errorf("with no callback the file is still there: %v", err)
	}
}
