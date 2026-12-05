package dashdecrypt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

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

// A withheld entry that cannot be read, such as one damaged on disk, is
// dropped, and the rest of decrypt.json still loads: the AdaptationSet
// stays decrypted, so its next segments are not stored as ciphertext beside
// the clear ones. The dropped entry leaves no warning and nothing to fetch.
func TestUnreadableWithheldEntryIsDropped(t *testing.T) {
	dir := t.TempDir()
	storedVideo(t, dir, videoKey)
	statePath := filepath.Join(v0Loc(dir).ASDir(), StateFileName)
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	damaged := bytes.Replace(raw, []byte(`"reps":`), []byte(`"withheld":{"v0":42},"reps":`), 1)
	if bytes.Equal(damaged, raw) {
		t.Fatalf("no reps in %s", raw)
	}
	if err := store.Write(statePath, damaged); err != nil {
		t.Fatal(err)
	}

	loaded := loadedRegistry(t, dir, videoKey)
	if !loaded.isDecrypted(ASKey{"p0", "0"}) {
		t.Fatalf("%s with an unreadable withheld entry did not load as decrypted", StateFileName)
	}
	if w, ok := warningOf(loaded.Warnings(nil, true), KindMissingKey); ok {
		t.Errorf("missing_key warning %+v from a dropped entry", w)
	}
	if got := loaded.PlanRefetch(nil); len(got) != 0 {
		t.Errorf("PlanRefetch = %v, want none", segNos(got))
	}
	seg := readFixture(t, "cenc", "video", "avc1", "seg-1.m4s")
	if err := loaded.DecryptSegment(segTask(1), seg); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(mdat(t, seg), mdat(t, readFixture(t, "clear", "video", "avc1", "seg-1.m4s"))) {
		t.Error("a segment of the loaded AdaptationSet was not decrypted")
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
	r.mu.RLock()
	s := r.records[ASKey{"p0", "0"}]["v0"].segs[0]
	r.mu.RUnlock()
	if start, end, ok := s.span(); !ok || start != 0.5 || end != 1 {
		t.Errorf("span = %v, %v, %v; want 0.5, 1, true", start, end, ok)
	}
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

// bounded bounds r's withheld records as Open does when given bound.
func bounded(r *Registry, bound int) *Registry {
	r.mu.Lock()
	r.bound = bound
	r.mu.Unlock()
	return r
}

// Under a channel's retention, withheld records follow what the index
// keeps, by media time: a store anywhere trims every period's records to
// the window the index reports for it, also those of an AdaptationSet
// none of whose representations stores again, and drops all of a period
// the index has let go of. Segment numbers are never compared across
// AdaptationSets. Without records nothing asks the index, and without the
// bound a store ends only its own segment's record.
func TestWithheldFollowsRetentionByTime(t *testing.T) {
	r := bounded(decryptedVideo(t, t.TempDir(), videoKey), 1000)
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
	r := bounded(decryptedVideo(t, t.TempDir(), videoKey), 5)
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

// Run writes changes to the withheld records while it runs and once more
// when it stops, and a large record is written less often.
func TestRunWritesWithheldRecords(t *testing.T) {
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
	statePath := filepath.Join(v0Loc(dir).ASDir(), StateFileName)
	_, stop := runConverter(t, r, nil, run, nil)
	withholdN(t, r, 3, 3)
	deadline := time.Now().Add(5 * flushInterval)
	for {
		if raw, _ := os.ReadFile(statePath); bytes.Contains(raw, []byte(`"number":3`)) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Run did not write a withheld segment while it ran")
		}
		time.Sleep(10 * time.Millisecond)
	}
	withholdN(t, r, 4, 4)
	stop()
	if raw, _ := os.ReadFile(statePath); !bytes.Contains(raw, []byte(`"number":4`)) {
		t.Errorf("Run stopped without writing:\n%s", raw)
	}
}

// refusedAudio refuses r1, an audio init no key covers, in decryptedVideo's
// AdaptationSet, and returns the refusal, the init and a segment of it.
// The init is not stored, so a withheld segment of r1 can only be timed by
// the timescale addRep read from it.
func refusedAudio(t *testing.T) (*Registry, error, []byte, []byte) {
	t.Helper()
	audio := readFixture(t, "cenc", "audio", "und", "mp4a.40.2", "init.mp4")
	seg := readFixture(t, "cenc", "audio", "und", "mp4a.40.2", "seg-2.m4s")
	r := decryptedVideo(t, t.TempDir(), videoKey)
	_, err := r.prepareInit(context.Background(), task("r1"), audio, false, nil)
	if refused := (*RefusedError)(nil); !errors.As(err, &refused) || len(refused.KIDs) == 0 {
		t.Fatalf("prepareInit = %v, want a RefusedError for want of a key", err)
	}
	return r, err, audio, seg
}

// startTimescaleOf returns the timescale segment n of r1 was recorded timed in.
func startTimescaleOf(t *testing.T, r *Registry, n uint64) uint32 {
	t.Helper()
	r.mu.RLock()
	defer r.mu.RUnlock()
	rec := r.recordOf(ASKey{"p0", "0"}, "r1", false)
	if rec == nil || !rec.has(n, nil) {
		t.Fatalf("segment %d of r1 is not recorded", n)
	}
	return rec.segs[rec.at[n]].StartTimescale
}

func abandonR1(r *Registry, n uint64, seg []byte, err error) {
	tk := task("r1")
	tk.SegNo = n
	r.SegmentAbandoned(tk, seg, err)
}

// A refused representation's init is not stored, so the timescale its
// withheld segments are timed in is the one addRep read from it. It stays
// when the record of the representation empties, as a VOD refetches its
// segments: the next segment withheld is still timed.
func TestRefusedRepKeepsItsTimescaleWhenItsRecordEmpties(t *testing.T) {
	r, refusal, audio, seg := refusedAudio(t)
	want, err := validate.TimescaleFromInitBytes(audio)
	if err != nil || want == 0 {
		t.Fatalf("audio init timescale %d, %v", want, err)
	}
	abandonR1(r, 5, seg, refusal)
	if got := startTimescaleOf(t, r, 5); got != want {
		t.Fatalf("segment 5 timed in %d, want the refused init's %d", got, want)
	}
	tk := task("r1")
	tk.SegNo = 5
	r.Refetched([]*queue.SegmentTask{tk})
	if rec := recordedOf(r, ASKey{"p0", "0"}, "r1"); len(rec) != 0 {
		t.Fatalf("r1 still records %v after Refetched", rec)
	}
	abandonR1(r, 6, seg, refusal)
	if got := startTimescaleOf(t, r, 6); got != want {
		t.Errorf("segment 6, withheld after the record emptied, timed in %d, want %d", got, want)
	}
}

// When a representation's init is refused again and its timescale cannot
// be read, the one read from its earlier init is not used for its withheld
// segments.
func TestUnreadableInitDropsTheEarlierTimescale(t *testing.T) {
	r, refusal, _, seg := refusedAudio(t)
	abandonR1(r, 5, seg, refusal)
	if startTimescaleOf(t, r, 5) == 0 {
		t.Fatal("segment 5 not timed after the first refusal")
	}
	if _, err := r.prepareInit(context.Background(), task("r1"), []byte("not an init"), false, nil); err == nil {
		t.Fatal("an unreadable init was accepted")
	}
	abandonR1(r, 6, seg, refusal)
	if got := startTimescaleOf(t, r, 6); got != 0 {
		t.Errorf("segment 6 timed in %d after an unreadable init, want 0 (untimed)", got)
	}
}

// putSpan records segment n of representation rep of AdaptationSet as of r
// as withheld for a key r holds, playing from start to end seconds, as
// ingest would record it from the segment's tfdt and duration. It sets the
// record directly, since the public path (DecryptSegment) times a segment
// by a fixture's tfdt, which these cases cannot choose. A zero end records
// no timing at all, as for a segment whose tfdt could not be read.
func putSpan(t *testing.T, r *Registry, as ASKey, rep string, n uint64, start, end float64) {
	t.Helper()
	s := withheldSegment{Number: n, KIDs: []cenc.KID{mustKey(t, videoKey).KID}}
	if end > 0 {
		s.Start, s.StartTimescale = uint64(math.Round(start*1000)), 1000
		s.Duration, s.Timescale = uint64(math.Round((end-start)*1000)), 1000
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.decrypted[as]; !ok {
		r.decrypted[as] = asState{Reps: map[string]cenc.TrackProtection{}}
	}
	r.mediaTypes[as] = "video"
	r.recordOf(as, rep, true).put(s)
	r.touch(as)
}

// planned lists tasks as period/AdaptationSet/segment.
func planned(tasks []*queue.SegmentTask) []string {
	var out []string
	for _, t := range tasks {
		out = append(out, fmt.Sprintf("%s/%s/%d", t.PeriodID, t.ASID, t.SegNo))
	}
	return out
}

// A bounded registry plans for a VOD of a channel that deleted what it aged
// out: of a period, the VOD holds what it publishes and the withheld
// segments that adjoin it by media time, directly or through each other:
// those withheld before the first segment stored, past the last, or in a
// gap. An older block is not planned: it would come back alone before a
// gap, and is dropped from the record, which is written at once. A period
// the VOD holds nothing of cannot be judged, and is neither planned nor
// forgotten. Time decides, not segment numbers, which AdaptationSets count
// differently, so an AdaptationSet the VOD publishes nothing of is judged
// by the period's other ones.
func TestPlanRefetchBoundedByVODStart(t *testing.T) {
	r := bounded(decryptedVideo(t, t.TempDir(), videoKey), 1000)
	video, audio, gone := ASKey{"p", "0"}, ASKey{"p", "1"}, ASKey{"gone", "0"}
	// Video: 30 is an old block; 48 and 49 lead up to 50, 47 of unknown
	// duration (start == end) before them; 60 trails; 61 has no timing.
	putSpan(t, r, video, "r0", 30, 60, 62)
	putSpan(t, r, video, "r0", 47, 94, 94)
	putSpan(t, r, video, "r0", 48, 96, 98)
	putSpan(t, r, video, "r0", 49, 98, 100)
	putSpan(t, r, video, "r0", 60, 120, 122)
	putSpan(t, r, video, "r0", 61, 0, 0)
	// Audio, all withheld, numbered lower than video for the same time.
	for _, n := range []uint64{10, 11, 49, 50, 54} {
		putSpan(t, r, audio, "r1", n, 2.048*float64(n-1), 2.048*float64(n))
	}
	putSpan(t, r, gone, "r0", 5, 10, 12)

	// The VOD publishes video 50 to 55 of p, from 100 s, and nothing of
	// "gone".
	got := r.PlanRefetch(map[string]float64{"p": 100})
	if want := []string{"p/0/47", "p/0/48", "p/0/49", "p/0/60", "p/0/61", "p/1/49", "p/1/50", "p/1/54"}; !slices.Equal(planned(got), want) {
		t.Errorf("planned %v, want %v", planned(got), want)
	}
	if got, want := recordedOf(r, video, "r0"), []uint64{47, 48, 49, 60, 61}; !slices.Equal(got, want) {
		t.Errorf("p video recorded %v, want %v: 30 dropped", got, want)
	}
	if got, want := recordedOf(r, audio, "r1"), []uint64{49, 50, 54}; !slices.Equal(got, want) {
		t.Errorf("p audio recorded %v, want %v: 10 and 11 dropped", got, want)
	}
	if got := recordedOf(r, gone, "r0"); !slices.Equal(got, []uint64{5}) {
		t.Errorf("gone recorded %v, want 5: left recorded, not planned", got)
	}
	r.mu.RLock()
	unwritten := len(r.dirty)
	r.mu.RUnlock()
	if unwritten != 0 {
		t.Errorf("%d AdaptationSets left unwritten after segments were dropped", unwritten)
	}
}

// An unbounded registry plans every withheld segment whose keys are held,
// whatever the VOD starts say: its VOD holds all that the channel stored.
func TestPlanRefetchUnboundedIgnoresVODStarts(t *testing.T) {
	r := decryptedVideo(t, t.TempDir(), videoKey)
	putSpan(t, r, ASKey{"p", "0"}, "r0", 30, 60, 62)
	putSpan(t, r, ASKey{"p", "0"}, "r0", 60, 120, 122)
	putSpan(t, r, ASKey{"gone", "0"}, "r0", 5, 10, 12)
	r.mu.Lock()
	r.recordOf(ASKey{"p", "0"}, "r0", true).put(withheldSegment{Number: 70, KIDs: []cenc.KID{mustKey(t, missingKey).KID}})
	r.mu.Unlock()

	got := r.PlanRefetch(map[string]float64{"p": 100})
	if want := []string{"gone/0/5", "p/0/30", "p/0/60"}; !slices.Equal(planned(got), want) {
		t.Errorf("planned %v, want %v: segment 70 still lacks its key", planned(got), want)
	}
	if got := recordedOf(r, ASKey{"p", "0"}, "r0"); !slices.Equal(got, []uint64{30, 60, 70}) {
		t.Errorf("recorded %v, want all kept", got)
	}
}
