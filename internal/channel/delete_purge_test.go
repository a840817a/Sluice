package channel

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"

	"github.com/a840817a/sluice/internal/export"
	"github.com/a840817a/sluice/internal/hlskey"
	"github.com/a840817a/sluice/internal/store"
)

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// recreate starts a new channel under id "c" and returns how many segments
// its index restored from disk.
func recreate(t *testing.T, m *Manager) uint64 {
	t.Helper()
	rt, err := m.startForTest(context.Background(), "c", Config{
		SourceURL: "http://127.0.0.1:1/manifest.mpd", Enabled: true, IsVOD: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return storedSegments(rt.ActiveIndex())
}

// Without purge a channel's data stays, and a channel created later under the
// same ID resumes from it. The purge test below relies on this to show that
// purging is what makes the difference.
func TestDeleteWithoutPurgeLeavesDataARecreatedChannelResumes(t *testing.T) {
	m, rt, dataDir := bigVOD(t, 1)
	if storedSegments(rt.ActiveIndex()) == 0 {
		t.Fatal("fixture has no segments")
	}
	if err := m.Delete("c", DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if names := dirNames(t, store.ChannelDir(dataDir, "c")); !slices.Contains(names, "periods") {
		t.Fatalf("channel dir after a plain delete = %v", names)
	}
	if n := recreate(t, m); n == 0 {
		t.Fatal("a recreated channel did not resume from the data a plain delete left")
	}
}

// Purging removes everything but the Exports, which stay listed and
// downloadable, and a channel created later under the same ID starts empty.
func TestDeleteWithPurgeKeepsOnlyExports(t *testing.T) {
	m, _, dataDir := bigVOD(t, 1)
	old, err := m.StartExport("c", fullSel)
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, m, old.ID, export.StateCompleted)

	if err := m.Delete("c", DeleteOptions{PurgeData: true}); err != nil {
		t.Fatal(err)
	}
	if names := dirNames(t, store.ChannelDir(dataDir, "c")); !slices.Equal(names, []string{export.DirName}) {
		t.Fatalf("channel dir after purge = %v, want only %s", names, export.DirName)
	}
	if path, _, err := m.exports.File(old.ID); err != nil {
		t.Fatalf("the Export must stay downloadable: %v", err)
	} else if _, err := os.Stat(path); err != nil {
		t.Fatalf("the Export's file is gone: %v", err)
	}
	if n := recreate(t, m); n != 0 {
		t.Fatalf("a channel recreated after a purge restored %d segments", n)
	}
}

// With no Exports to keep, purging leaves no directory behind.
func TestDeleteWithPurgeRemovesTheDirectory(t *testing.T) {
	m, _, dataDir := bigVOD(t, 1)
	if err := m.Delete("c", DeleteOptions{PurgeData: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(store.ChannelDir(dataDir, "c")); !os.IsNotExist(err) {
		t.Fatalf("channel dir after purge: %v", err)
	}
	if _, ok := m.store.Get("c"); ok {
		t.Fatal("channel still configured")
	}
}

// A player's key request is not joined by Stop, so it can finish after a
// purge. The runtime's key cache must be closed by then, or its persist
// writes keys.json back into the purged directory.
func TestDeleteWithPurgeLeavesNoKeyStoreWriter(t *testing.T) {
	keySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(make([]byte, hlskey.KeyLength))
	}))
	defer keySrv.Close()

	gw := configForTest(t)
	m := newTestManager(t, gw)
	t.Cleanup(m.StopAll)
	rt, err := m.startForTest(context.Background(), "c", deadChannel())
	if err != nil {
		t.Fatal(err)
	}
	if rt.keys == nil {
		t.Fatal("a passthrough HLS channel has no key cache")
	}
	if err := m.Delete("c", DeleteOptions{PurgeData: true}); err != nil {
		t.Fatal(err)
	}
	// What the late player request would do: fetch a key and store it.
	if err := rt.keys.Checkpoint(context.Background(), []string{keySrv.URL + "/k.bin"}); !errors.Is(err, hlskey.ErrClosed) {
		t.Fatalf("key store write after Delete = %v, want ErrClosed", err)
	}
	if _, err := os.Stat(store.ChannelDir(gw.Store.DataDir, "c")); !os.IsNotExist(err) {
		t.Fatalf("channel dir after purge and a late key fetch: %v", err)
	}
}
