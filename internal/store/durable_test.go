package store

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteDurableCreatesParentsReplacesDataAndHonorsMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "state", "checkpoint.json")
	if err := WriteDurable(path, []byte("first"), 0o600); err != nil {
		t.Fatalf("first WriteDurable: %v", err)
	}
	if err := WriteDurable(path, []byte("replacement"), 0o640); err != nil {
		t.Fatalf("replacement WriteDurable: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read durable output: %v", err)
	}
	if !bytes.Equal(got, []byte("replacement")) {
		t.Errorf("durable output = %q, want replacement", got)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat durable output: %v", err)
	}
	if info.Mode().Perm() != 0o640 {
		t.Errorf("durable output mode = %o, want 640", info.Mode().Perm())
	}
}

// A channel with no periods directory has nothing to sync; one with stored
// media syncs cleanly; a directory that cannot be opened is reported.
func TestSyncChannel(t *testing.T) {
	dir := t.TempDir()
	if errs := SyncChannel(dir, "ch"); errs != nil {
		t.Fatalf("SyncChannel without media = %v, want nil", errs)
	}

	l := RepLocation{DataDir: dir, ChannelID: "ch", PeriodID: "0", MediaType: "video", ASID: "0", RepID: "r0"}
	if _, err := l.WriteSegment(1, ExtFMP4, []byte("x")); err != nil {
		t.Fatal(err)
	}
	if errs := SyncChannel(dir, "ch"); len(errs) != 0 {
		t.Fatalf("SyncChannel = %v, want none", errs)
	}

	if os.Geteuid() == 0 {
		t.Skip("a directory with no permissions is still readable as root")
	}
	if err := os.Chmod(l.Dir(), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(l.Dir(), 0o755) })
	if errs := SyncChannel(dir, "ch"); len(errs) == 0 {
		t.Error("SyncChannel reported nothing for a directory it cannot open")
	}
}
