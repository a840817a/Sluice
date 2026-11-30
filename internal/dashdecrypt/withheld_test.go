package dashdecrypt

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/a840817a/sluice/internal/store"
)

// v0Loc is where decryptedVideo's representation v0 is stored.
func v0Loc(dir string) store.RepLocation {
	return store.RepLocation{DataDir: dir, ChannelID: "c", PeriodID: "p0", MediaType: "video", ASID: "0", RepID: "v0"}
}

// A decrypt.json written before withheld segments were recorded one by one
// lists KIDs under "withheld". It still loads as a decrypted AdaptationSet,
// whose new segments are decrypted, with that entry dropped: it names no
// segment to fetch.
func TestLegacyWithheldLoads(t *testing.T) {
	dir := t.TempDir()
	decryptedVideo(t, dir, videoKey)
	loc := v0Loc(dir)
	if err := store.Write(loc.InitPath(), readFixture(t, "cenc", "video", "avc1", "init.mp4")); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(loc.ASDir(), StateFileName)
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	legacy := bytes.Replace(raw, []byte(`"reps":`), []byte(`"withheld":{"v0":["50505050505050505050505050505050"]},"reps":`), 1)
	if bytes.Equal(legacy, raw) {
		t.Fatalf("no reps in %s", raw)
	}
	if err := store.Write(statePath, legacy); err != nil {
		t.Fatal(err)
	}

	loaded := loadedRegistry(t, dir, videoKey)
	if !loaded.isDecrypted(ASKey{"p0", "0"}) {
		t.Fatalf("a legacy %s did not load as decrypted", StateFileName)
	}
	if ws := loaded.Warnings(nil, true); len(ws) != 0 {
		t.Errorf("warnings = %+v, want none", ws)
	}
	seg := readFixture(t, "cenc", "video", "avc1", "seg-1.m4s")
	if err := loaded.DecryptSegment(segTask(1), seg); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(mdat(t, seg), mdat(t, readFixture(t, "clear", "video", "avc1", "seg-1.m4s"))) {
		t.Error("a segment of the loaded AdaptationSet was not decrypted")
	}
}

// withholdN withholds segments from..to of v0 of r for want of missingKey.
func withholdN(t *testing.T, r *Registry, from, to uint64) {
	t.Helper()
	video, missing := mustKey(t, videoKey), mustKey(t, missingKey)
	seg := rotated(t, videoRep, "seg-1.m4s", video, missing)
	for n := from; n <= to; n++ {
		if err := r.DecryptSegment(segTask(n), slices.Clone(seg)); err == nil {
			t.Fatal("decrypted without the key")
		}
	}
}

func recorded(r *Registry) []uint64 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []uint64
	for _, s := range r.decrypted[ASKey{"p0", "0"}].Withheld["v0"] {
		out = append(out, s.Number)
	}
	return out
}

// Under a channel's live retention the record of a representation stays
// bounded however long its segments are withheld: it keeps the most recent
// BoundWithheld of them, and a stored segment drops the records of segments
// the channel let go of. A stored segment ends its own record in
// any case, and without the bound only that one.
func TestWithheldStaysBoundedUnderRetention(t *testing.T) {
	r := decryptedVideo(t, t.TempDir(), videoKey)
	r.BoundWithheld(5)
	withholdN(t, r, 1, 1000)
	if got := recorded(r); !slices.Equal(got, []uint64{996, 997, 998, 999, 1000}) {
		t.Fatalf("after 1000 withheld segments: recorded %v, want the last 5", got)
	}
	r.SegmentStored(segTask(998), 997)
	if got := recorded(r); !slices.Equal(got, []uint64{997, 999, 1000}) {
		t.Errorf("after 998 stored with segments below 997 let go of: recorded %v, want 997, 999, 1000", got)
	}

	unbounded := decryptedVideo(t, t.TempDir(), videoKey)
	withholdN(t, unbounded, 1, 10)
	unbounded.SegmentStored(segTask(4), 9)
	if got := recorded(unbounded); len(got) != 9 || slices.Contains(got, 4) {
		t.Errorf("unbounded, after 4 stored: recorded %v, want 1 to 10 but 4", got)
	}
}

// Flush writes what changed, and keeps what it failed to write for the
// next Flush.
func TestFlushRetriesAFailedWrite(t *testing.T) {
	dir := t.TempDir()
	r := decryptedVideo(t, dir, videoKey)
	asDir := v0Loc(dir).ASDir()
	statePath := filepath.Join(asDir, StateFileName)
	withholdN(t, r, 3, 3)
	if err := os.Chmod(asDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(asDir, 0o700) })
	r.Flush()
	if raw, _ := os.ReadFile(statePath); bytes.Contains(raw, []byte("withheld")) {
		t.Skip("the directory is still writable (running as root?)")
	}
	if !r.dirty[ASKey{"p0", "0"}] {
		t.Fatal("a failed write was forgotten")
	}
	if err := os.Chmod(asDir, 0o700); err != nil {
		t.Fatal(err)
	}
	r.Flush()
	if raw, _ := os.ReadFile(statePath); !bytes.Contains(raw, []byte(`"number":3`)) {
		t.Errorf("%s after the retried Flush:\n%s", StateFileName, raw)
	}
	if len(r.dirty) != 0 {
		t.Errorf("dirty = %v after a successful Flush", r.dirty)
	}
}
