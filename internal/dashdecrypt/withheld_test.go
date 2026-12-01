package dashdecrypt

import (
	"bytes"
	"context"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/a840817a/sluice/internal/cenc"
	"github.com/a840817a/sluice/internal/queue"
	"github.com/a840817a/sluice/internal/store"
	"github.com/a840817a/sluice/internal/validate"
)

// v0Loc is where decryptedVideo's representation v0 is stored.
func v0Loc(dir string) store.RepLocation {
	return store.RepLocation{DataDir: dir, ChannelID: "c", PeriodID: "p0", MediaType: "video", ASID: "0", RepID: "v0"}
}

// storedVideo is decryptedVideo with v0's init stored as ingest would store
// it, so load finds the AdaptationSet and a withheld segment can be timed.
func storedVideo(t *testing.T, dir string, keys ...string) *Registry {
	t.Helper()
	r := decryptedVideo(t, dir, keys...)
	if err := store.Write(v0Loc(dir).InitPath(), readFixture(t, "cenc", "video", "avc1", "init.mp4")); err != nil {
		t.Fatal(err)
	}
	return r
}

// A decrypt.json written before withheld segments were recorded one by one
// lists KIDs under "withheld". It still loads as a decrypted AdaptationSet,
// whose new segments are decrypted. Its KIDs name no segment to fetch, but
// still keep the missing_key warning and offer the representation again
// when their key is added, which ends them, also on disk.
func TestLegacyWithheldLoads(t *testing.T) {
	dir := t.TempDir()
	storedVideo(t, dir, videoKey)
	statePath := filepath.Join(v0Loc(dir).ASDir(), StateFileName)
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	missing := mustKey(t, missingKey)
	legacy := bytes.Replace(raw, []byte(`"reps":`), []byte(`"withheld":{"v0":["`+missing.KID.String()+`"]},"reps":`), 1)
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
	w, ok := warningOf(loaded.Warnings(nil, true), KindMissingKey)
	if !ok || !slices.Equal(w.KIDs, []string{missing.KID.String()}) || !strings.Contains(w.Message, "v0") {
		t.Errorf("warnings = %+v, want missing_key for the legacy KID naming v0", loaded.Warnings(nil, true))
	}
	if got := loaded.Refetchable(); len(got) != 0 {
		t.Errorf("Refetchable = %v, want none: a legacy entry names no segment", segNos(got))
	}
	seg := readFixture(t, "cenc", "video", "avc1", "seg-1.m4s")
	if err := loaded.DecryptSegment(segTask(1), seg); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(mdat(t, seg), mdat(t, readFixture(t, "clear", "video", "avc1", "seg-1.m4s"))) {
		t.Error("a segment of the loaded AdaptationSet was not decrypted")
	}

	if got := reoffered(loaded, missing); !slices.Equal(got, []string{queue.RepKey("c", "p0", "0", "v0")}) {
		t.Errorf("AddKeys(legacy KID) reoffered %v, want v0", got)
	}
	if ws := loaded.Warnings(nil, true); len(ws) != 0 {
		t.Errorf("warnings after the key = %+v, want none", ws)
	}
	loaded.Flush()
	if raw, _ := os.ReadFile(statePath); bytes.Contains(raw, []byte(missing.KID.String())) {
		t.Errorf("%s still lists the legacy KID once its key is held:\n%s", StateFileName, raw)
	}
}

// A withheld segment is recorded with when it plays, by its tfdt in its
// track's timescale, the clock the index times stored segments by.
func TestWithheldSegmentIsTimed(t *testing.T) {
	r := storedVideo(t, t.TempDir(), videoKey)
	task := segTask(2)
	task.Duration, task.Timescale = 6144, 12288
	if err := r.DecryptSegment(task, rotated(t, videoRep, "seg-2.m4s", mustKey(t, videoKey), mustKey(t, missingKey))); err == nil {
		t.Fatal("decrypted without the key")
	}
	// seg-2 starts half a second in: tfdt 6144 at 12288 a second.
	if start, end, ok := r.MediaSpan(segTask(2)); !ok || start != 0.5 || end != 1 {
		t.Errorf("MediaSpan = %v, %v, %v; want 0.5, 1, true", start, end, ok)
	}
	r.mu.RLock()
	s := r.records[ASKey{"p0", "0"}]["v0"].segs[0]
	r.mu.RUnlock()
	if s.StartTimescale != 12288 {
		t.Errorf("recorded start timescale %d, want the video track's 12288", s.StartTimescale)
	}
}

// The track timescale a withheld segment is timed in follows the init
// stored for its representation: a new init that changes the timescale
// replaces the cached one.
func TestTimingFollowsAStoredInit(t *testing.T) {
	dir := t.TempDir()
	r := storedVideo(t, dir, videoKey)
	seg := readFixture(t, "cenc", "video", "avc1", "seg-2.m4s")
	tk := segTask(2)
	if _, ts := r.timing(tk, seg); ts != 12288 {
		t.Fatalf("timescale %d, want the video track's 12288", ts)
	}
	audio := readFixture(t, "cenc", "audio", "und", "mp4a.40.2", "init.mp4")
	want, err := validate.TimescaleFromInitBytes(audio)
	if err != nil || want == 12288 {
		t.Fatalf("audio init timescale %d, %v: need one that differs from 12288", want, err)
	}
	if err := store.Write(v0Loc(dir).InitPath(), audio); err != nil {
		t.Fatal(err)
	}
	r.initStored(tk)
	if _, ts := r.timing(tk, seg); ts != want {
		t.Errorf("timescale %d after a new init was stored, want %d", ts, want)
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

// putTimed records segment n of representation rep of AdaptationSet as of
// r as withheld for missingKey, playing from 2n to 2n+2 seconds.
func putTimed(t *testing.T, r *Registry, as ASKey, rep string, n uint64) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.decrypted[as]; !ok {
		r.decrypted[as] = asState{Reps: map[string]cenc.TrackProtection{}}
	}
	r.recordOf(as, rep, true).put(withheldSegment{Number: n, Start: 2 * n, StartTimescale: 1, Duration: 2, Timescale: 1,
		KIDs: []cenc.KID{mustKey(t, missingKey).KID}})
	r.touch(as)
}

func recordedOf(r *Registry, as ASKey, rep string) []uint64 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []uint64
	if rec := r.records[as][rep]; rec != nil {
		for n := range rec.at {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}

func recorded(r *Registry) []uint64 { return recordedOf(r, ASKey{"p0", "0"}, "v0") }

// Under a channel's retention, withheld records follow what the index
// keeps, by media time: a store anywhere trims every period's records to
// the window the index reports for it, also those of an AdaptationSet
// none of whose representations stores again, and drops all of a period
// the index has let go of. Segment numbers are never compared across
// AdaptationSets. Without records nothing asks the index, and without the
// bound a store ends only its own segment's record.
func TestWithheldFollowsRetentionByTime(t *testing.T) {
	r := decryptedVideo(t, t.TempDir(), videoKey)
	r.BoundWithheld(1000)
	asked := 0
	since := map[string]float64{}
	retainedSince := func(p string) (float64, bool) {
		asked++
		v, ok := since[p]
		return v, ok
	}
	stored := &queue.SegmentTask{ChannelID: "c", PeriodID: "p1", ASID: "0", RepID: "v", MediaType: "video", SegNo: 500}
	r.SegmentStored(stored, retainedSince)
	if asked != 0 {
		t.Errorf("the index was asked %d times with nothing recorded", asked)
	}

	audio, video := ASKey{"p1", "1"}, ASKey{"p1", "0"}
	for n := uint64(1); n <= 100; n++ {
		putTimed(t, r, audio, "a", n)
		putTimed(t, r, ASKey{"p0", "0"}, "v0", n)
	}
	putTimed(t, r, video, "v", 7)
	// One whose time could not be read: it goes only with its period.
	r.mu.Lock()
	r.recordOf(ASKey{"p0", "0"}, "v0", true).put(withheldSegment{Number: 500, KIDs: []cenc.KID{mustKey(t, missingKey).KID}})
	r.mu.Unlock()
	// p1's window starts at 150 s: audio 1..74 end before it (74 ends at
	// 150, which is not before), whatever video numbers p1 stores.
	since["p1"] = 150
	r.SegmentStored(stored, retainedSince)
	if got := recordedOf(r, audio, "a"); len(got) != 27 || got[0] != 74 {
		t.Errorf("p1 audio after the window moved to 150 s: %d records from %v, want 74 to 100", len(got), got[:min(3, len(got))])
	}
	if got := recordedOf(r, video, "v"); len(got) != 0 {
		t.Errorf("p1 video segment 7 (14-16 s) kept: %v", got)
	}
	if got := recorded(r); len(got) != 101 {
		t.Errorf("p0 records = %d, want 101: the index says nothing of p0", len(got))
	}
	since["p0"] = math.Inf(1)
	r.SegmentStored(stored, retainedSince)
	if got := recorded(r); len(got) != 0 {
		t.Errorf("p0 records after the index let p0 go = %v, want none", got)
	}

	unbounded := decryptedVideo(t, t.TempDir(), videoKey)
	withholdN(t, unbounded, 1, 10)
	unbounded.SegmentStored(segTask(4), func(string) (float64, bool) { t.Error("an unbounded registry asked the index"); return 0, false })
	if got := recorded(unbounded); len(got) != 9 || slices.Contains(got, 4) {
		t.Errorf("unbounded, after 4 stored: recorded %v, want 1 to 10 but 4", got)
	}
}

// The bound per representation keeps the most recently withheld.
func TestWithheldKeepsAtMostTheBound(t *testing.T) {
	r := decryptedVideo(t, t.TempDir(), videoKey)
	r.BoundWithheld(5)
	withholdN(t, r, 1, 1000)
	if got := recorded(r); !slices.Equal(got, []uint64{996, 997, 998, 999, 1000}) {
		t.Errorf("after 1000 withheld segments: recorded %v, want the last 5", got)
	}
}

// Recording a withheld segment costs the same however many are recorded:
// the record is not copied per segment, also while a snapshot of it is
// being written.
func TestWithholdCostDoesNotGrowWithTheRecord(t *testing.T) {
	r := decryptedVideo(t, t.TempDir(), videoKey)
	kids := []cenc.KID{mustKey(t, missingKey).KID}
	n := uint64(0)
	perSegment := func(count int) float64 {
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		for range count {
			n++
			r.withhold(segTask(n), nil, kids)
		}
		runtime.ReadMemStats(&after)
		return float64(after.TotalAlloc-before.TotalAlloc) / float64(count)
	}
	perSegment(1000)
	small := perSegment(1000)
	perSegment(50000)
	r.mu.Lock()
	r.snapshotLocked(ASKey{"p0", "0"})
	r.mu.Unlock()
	large := perSegment(1000)
	// One copy of a 52k-entry record is several MB; spread over 1000
	// segments that is still thousands of bytes each.
	if large > 2*small+512 {
		t.Errorf("withhold allocates %.0f bytes a segment with 52k recorded, %.0f with 1k", large, small)
	}
}

// Flush writes what changed, and keeps what it failed to write for the
// next Flush, warning once however often it fails.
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
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	for range 3 {
		r.Flush()
	}
	if raw, _ := os.ReadFile(statePath); bytes.Contains(raw, []byte("withheld")) {
		t.Skip("the directory is still writable (running as root?)")
	}
	if n := strings.Count(logs.String(), "not recorded on disk"); n != 1 {
		t.Errorf("three failed Flushes warned %d times, want once:\n%s", n, logs.String())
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

// RunFlusher writes changes while it runs and once more when it stops, and
// a large record is written less often.
func TestRunFlusher(t *testing.T) {
	if d := flushDelay(0); d != flushInterval {
		t.Errorf("flushDelay(0) = %v, want %v", d, flushInterval)
	}
	if d := flushDelay(4 * flushBytesPerInterval); d != 5*flushInterval {
		t.Errorf("flushDelay(4 intervals' bytes) = %v, want %v", d, 5*flushInterval)
	}
	if d := flushDelay(1 << 40); d != maxFlushDelay {
		t.Errorf("flushDelay(1 TiB) = %v, want %v", d, maxFlushDelay)
	}
	dir := t.TempDir()
	r := decryptedVideo(t, dir, videoKey)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.RunFlusher(ctx); close(done) }()
	withholdN(t, r, 3, 3)
	cancel()
	<-done
	if raw, _ := os.ReadFile(filepath.Join(v0Loc(dir).ASDir(), StateFileName)); !bytes.Contains(raw, []byte(`"number":3`)) {
		t.Errorf("RunFlusher stopped without writing:\n%s", raw)
	}
}
