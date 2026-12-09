package dashdecrypt

import (
	"math"
	"slices"
	"testing"

	"github.com/a840817a/sluice/internal/cenc"
	"github.com/a840817a/sluice/internal/queue"
)

// trimming makes r trim its withheld records by retention, as Open does with
// TrimByRetainedSince.
func trimming(r *Registry) *Registry {
	r.mu.Lock()
	TrimByRetainedSince()(r)
	r.mu.Unlock()
	return r
}

func TestOpenAppliesTrimByRetainedSince(t *testing.T) {
	dir := t.TempDir()
	plain, err := Open(dir, "c", cenc.KeySet{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	trims, err := Open(dir, "c", cenc.KeySet{}, 0, TrimByRetainedSince())
	if err != nil {
		t.Fatal(err)
	}
	if plain.trims || plain.bound != 0 || !trims.trims || trims.bound != 0 {
		t.Errorf("plain: trims %v bound %d; trimming: trims %v bound %d; want false 0 and true 0",
			plain.trims, plain.bound, trims.trims, trims.bound)
	}
}

// A channel whose history is limited, and whose index has trimmed nothing,
// loses no withheld record: its VOD holds everything it stored, so a block
// of withheld segments that does not adjoin the VOD's first segment is
// still refetched, where a bounded registry (a window that deletes what it
// ages out) drops it. Nothing asks the registry to filter by adjoining.
func TestUntrimmedLimitedRegistryDropsNoWithheldBlock(t *testing.T) {
	untrimmed := func(string) (float64, bool) { return 0, true }
	video := ASKey{"p", "0"}
	fill := func(r *Registry) {
		// 30 is an old block that does not adjoin the VOD from 100 s; 48 and
		// 49 lead up to it; 60 trails; 61 has no timing.
		putSpan(t, r, video, "r0", 30, 60, 62)
		putSpan(t, r, video, "r0", 48, 96, 98)
		putSpan(t, r, video, "r0", 49, 98, 100)
		putSpan(t, r, video, "r0", 60, 120, 122)
		putSpan(t, r, video, "r0", 61, 0, 0)
	}
	stored := &queue.SegmentTask{ChannelID: "c", PeriodID: "p", ASID: "0", RepID: "r0", MediaType: "video", SegNo: 500}

	limited := trimming(decryptedVideo(t, t.TempDir(), videoKey))
	fill(limited)
	limited.SegmentStored(stored, untrimmed)
	limited.Trimmed(untrimmed)
	got := limited.planRefetch(map[string]float64{"p": 100})
	if want := []string{"p/0/30", "p/0/48", "p/0/49", "p/0/60", "p/0/61"}; !slices.Equal(planned(got), want) {
		t.Errorf("limited, untrimmed: planned %v, want %v", planned(got), want)
	}
	if got, want := recordedOf(limited, video, "r0"), []uint64{30, 48, 49, 60, 61}; !slices.Equal(got, want) {
		t.Errorf("limited, untrimmed: recorded %v, want %v", got, want)
	}

	// The same records under a bound lose 30.
	window := bounded(decryptedVideo(t, t.TempDir(), videoKey), 1000)
	fill(window)
	got = window.planRefetch(map[string]float64{"p": 100})
	if want := []string{"p/0/48", "p/0/49", "p/0/60", "p/0/61"}; !slices.Equal(planned(got), want) {
		t.Errorf("window: planned %v, want %v", planned(got), want)
	}
}

// A registry that trims by retention drops, on Trimmed and on the next
// segment stored, exactly the records that play before what the index now
// retains: the record whose timing is unknown goes only with its whole
// period, a period the index cannot tell is left alone, and a cutoff of 0
// drops nothing.
func TestTrimmedDropsWithheldRecordsBeforeRetainedSince(t *testing.T) {
	r := trimming(decryptedVideo(t, t.TempDir(), videoKey))
	video, audio, other := ASKey{"p0", "0"}, ASKey{"p0", "1"}, ASKey{"p1", "0"}
	for n := uint64(1); n <= 10; n++ {
		putTimed(t, r, video, "v", n) // 2n to 2n+2 s
		putTimed(t, r, audio, "a", n)
		putTimed(t, r, other, "v", n)
	}
	r.mu.Lock()
	r.recordOf(video, "v", true).put(withheldSegment{Number: 500, KIDs: []cenc.KID{mustKey(t, missingKey).KID}})
	r.mu.Unlock()

	since := map[string]float64{"p0": 0}
	asked := 0
	retainedSince := func(p string) (float64, bool) {
		asked++
		v, ok := since[p]
		return v, ok
	}
	counts := func() (int, int, int) {
		return len(recordedOf(r, video, "v")), len(recordedOf(r, audio, "a")), len(recordedOf(r, other, "v"))
	}

	// Untrimmed: nothing goes.
	r.Trimmed(retainedSince)
	if v, a, o := counts(); v != 11 || a != 10 || o != 10 {
		t.Fatalf("untrimmed: %d, %d, %d records, want 11, 10, 10", v, a, o)
	}

	// History starts at 10 s in p0: segments ending before 10 s go, which
	// is 1 to 3 (4 plays 8 to 10, which does not end before). p1 is not told.
	since["p0"] = 10
	r.Trimmed(retainedSince)
	if got, want := recordedOf(r, video, "v"), append(seqNos(4, 10), 500); !slices.Equal(got, want) {
		t.Errorf("video after Trimmed: %v, want %v", got, want)
	}
	if got, want := recordedOf(r, audio, "a"), seqNos(4, 10); !slices.Equal(got, want) {
		t.Errorf("audio after Trimmed: %v, want %v", got, want)
	}
	if got := recordedOf(r, other, "v"); len(got) != 10 {
		t.Errorf("p1, which the index cannot tell, has %d records, want 10", len(got))
	}

	// The next segment stored in p0 applies a later cutoff; its own record
	// ends too.
	since["p0"] = 16
	r.SegmentStored(&queue.SegmentTask{ChannelID: "c", PeriodID: "p0", ASID: "0", RepID: "v", MediaType: "video", SegNo: 9}, retainedSince)
	if got, want := recordedOf(r, video, "v"), []uint64{7, 8, 10, 500}; !slices.Equal(got, want) {
		t.Errorf("video after a store: %v, want %v: 7 ends at 16, 9 was stored", got, want)
	}
	if got, want := recordedOf(r, audio, "a"), seqNos(7, 10); !slices.Equal(got, want) {
		t.Errorf("audio after a store: %v, want %v", got, want)
	}

	// The same cutoff again does nothing more; a whole period gone takes
	// every record, the untimed one too.
	before := asked
	r.Trimmed(retainedSince)
	if asked == before {
		t.Error("Trimmed did not ask the index")
	}
	since["p0"] = math.Inf(1)
	r.Trimmed(retainedSince)
	if v, a, _ := counts(); v != 0 || a != 0 {
		t.Errorf("a period let go whole keeps %d video and %d audio records", v, a)
	}
	if got := recordedOf(r, other, "v"); len(got) != 10 {
		t.Errorf("p1 lost records: %v", got)
	}
}

func seqNos(from, to uint64) []uint64 {
	var out []uint64
	for n := from; n <= to; n++ {
		out = append(out, n)
	}
	return out
}

// A registry that trims by no retention asks the index nothing and drops
// nothing on Trimmed, as SegmentStored does not for it.
func TestTrimmedDoesNothingWithoutRetention(t *testing.T) {
	r := decryptedVideo(t, t.TempDir(), videoKey)
	putTimed(t, r, ASKey{"p0", "0"}, "v", 1)
	r.Trimmed(func(string) (float64, bool) {
		t.Error("a registry with no retention asked the index")
		return math.Inf(1), true
	})
	if got := recordedOf(r, ASKey{"p0", "0"}, "v"); len(got) != 1 {
		t.Errorf("recorded %v, want the one record", got)
	}
}
