package index

import (
	"fmt"
	"math"
	"slices"
	"sync"
	"testing"
)

func trimsRetention() Retention { return Retention{Trims: true} }

var (
	trimVideo = RepRef{PeriodID: "p0", ASID: "0", RepID: "v0", MediaType: MediaVideo}
	trimAudio = RepRef{PeriodID: "p0", ASID: "1", RepID: "a0", MediaType: MediaAudio}
)

// trimPath is where segment n of rep is stored in these tests.
func trimPath(ref RepRef, n uint64) string {
	return fmt.Sprintf("/data/%s/%s/%d.m4s", ref.PeriodID, ref.RepID, n)
}

// trimSeg is segment n of ref, 2 s long, starting at 2(n-1)+offset seconds
// on a 1000 Hz clock, with the file path trimPath gives it.
func trimSeg(ref RepRef, n uint64, offset float64) SegmentState {
	start := int64((2*float64(n-1) + offset) * 1000)
	return SegmentState{SegNo: n, StartPTS: start, EndPTS: start + 2000, Timescale: 1000, Path: trimPath(ref, n)}
}

// trimIndex returns an index that Trims, with segments first..last of video
// v0 (starting at 2(n-1) s) and audio a0 (0.5 s later) published in period
// p0.
func trimIndex(t *testing.T, first, last uint64) *ChannelIndex {
	t.Helper()
	ci := NewChannelIndex(PublishImmediately, trimsRetention())
	for _, ref := range []RepRef{trimVideo, trimAudio} {
		offset := 0.0
		if ref == trimAudio {
			offset = 0.5
		}
		for n := first; n <= last; n++ {
			ci.Commit(ref, trimSeg(ref, n, offset))
		}
	}
	return ci
}

func heldNos(ci *ChannelIndex, ref RepRef) []uint64 {
	rep := ci.FindRep(ref.PeriodID, ref.ASID, ref.RepID)
	if rep == nil {
		return nil
	}
	return segNos(rep.Held())
}

func trimPaths(ref RepRef, nos ...uint64) []string {
	var out []string
	for _, n := range nos {
		out = append(out, trimPath(ref, n))
	}
	return out
}

func checkSince(t *testing.T, ci *ChannelIndex, period string, want float64, wantOK bool) {
	t.Helper()
	got, ok := ci.RetainedSince(period)
	if ok != wantOK || got != want && !(math.IsInf(got, 1) && math.IsInf(want, 1)) {
		t.Errorf("RetainedSince(%q) = %v, %v; want %v, %v", period, got, ok, want, wantOK)
	}
}

// A Trims index behaves as an unbounded one: it holds everything, evicts
// nothing, expires nothing, and reports nothing for deletion, however much
// is committed. It says its history starts at the beginning.
func TestTrimsIndexKeepsEverythingUntilTrimmed(t *testing.T) {
	ci := NewChannelIndex(PublishImmediately, trimsRetention())
	var removed []string
	for n := uint64(1); n <= 3*LiveRingCapacity; n++ {
		removed = append(removed, ci.Commit(trimVideo, trimSeg(trimVideo, n, 0)).Removed...)
	}
	if len(removed) != 0 {
		t.Errorf("commits reported %d files for deletion", len(removed))
	}
	rep := ci.FindRep("p0", "0", "v0")
	if held := rep.Held(); len(held) != 3*LiveRingCapacity {
		t.Errorf("holds %d segments, want %d", len(held), 3*LiveRingCapacity)
	}
	if pub, com, exp := rep.StatusCounts(); pub != 3*LiveRingCapacity || com != 0 || exp != 0 {
		t.Errorf("published/committed/expired = %d/%d/%d, want %d/0/0", pub, com, exp, 3*LiveRingCapacity)
	}
	if got := rep.LetGo(); got != 0 {
		t.Errorf("letGo = %d, want 0", got)
	}
	checkSince(t, ci, "p0", 0, true)
	checkSince(t, ci, "nowhere", 0, false)
}

// TrimRep removes exactly the prefix, returns the removed files' paths,
// lets the numbers go, and leaves the lifetime ranges and the
// discontinuities the HLS playlists are numbered by alone.
func TestTrimRepRemovesAPrefix(t *testing.T) {
	for _, tc := range []struct {
		name         string
		through      uint64
		wantKept     []uint64
		wantRemoved  []uint64
		wantLetGo    uint64
		wantTrimmed  bool
		wantStartSec float64 // video's first kept start; audio keeps all, so the period's is audio's 0.5 s
	}{
		{"four of ten", 4, span(5, 10), span(1, 4), 4, true, 0.5},
		{"one", 1, span(2, 10), []uint64{1}, 1, true, 0.5},
		{"nothing below the first", 0, span(1, 10), nil, 0, false, 0},
		{"everything", 10, nil, span(1, 10), 10, true, 0.5},
		{"above the newest", 99, nil, span(1, 10), 10, true, 0.5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci := trimIndex(t, 1, 10)
			// A discontinuity begins segment 3, inside the prefix, and 8, outside.
			for _, n := range []uint64{3, 8} {
				s := trimSeg(trimVideo, n, 0)
				s.Discontinuity = true
				ci.Commit(trimVideo, s)
			}
			rep := ci.FindRep("p0", "0", "v0")
			wantFirst, wantLast, _ := rep.SegNoRange()

			got := ci.TrimRep(trimVideo, tc.through)
			if !slices.Equal(got, trimPaths(trimVideo, tc.wantRemoved...)) {
				t.Errorf("paths %v, want %v", got, trimPaths(trimVideo, tc.wantRemoved...))
			}
			if got := heldNos(ci, trimVideo); !slices.Equal(got, tc.wantKept) {
				t.Errorf("video holds %v, want %v", got, tc.wantKept)
			}
			if got := heldNos(ci, trimAudio); !slices.Equal(got, span(1, 10)) {
				t.Errorf("audio, not trimmed, holds %v", got)
			}
			if got := rep.LetGo(); got != tc.wantLetGo {
				t.Errorf("letGo = %d, want %d", got, tc.wantLetGo)
			}
			if first, last, ok := rep.SegNoRange(); !ok || first != wantFirst || last != wantLast {
				t.Errorf("lifetime range %d..%d, want %d..%d", first, last, wantFirst, wantLast)
			}
			if got := rep.Discontinuities(); !slices.Equal(got, []uint64{3, 8}) {
				t.Errorf("discontinuities %v, want [3 8]", got)
			}
			// The accessor the playlists read.
			tl := ci.Timeline("v0", nil)
			if len(tl) != 1 || tl[0].First != 1 || tl[0].Last != 10 || !slices.Equal(tl[0].Discontinuities, []uint64{3, 8}) ||
				!slices.Equal(segNos(tl[0].Segments), tc.wantKept) {
				t.Errorf("timeline %s, want p0[1..10 %v [3 8]]", timelineString(tl), tc.wantKept)
			}
			wantSince := 0.0
			if tc.wantTrimmed {
				wantSince = tc.wantStartSec
			}
			checkSince(t, ci, "p0", wantSince, true)
		})
	}
}

// Only a prefix goes: a number that is not the ring's, or that lies in a
// hole, removes everything up to it and nothing above, and a trim that asks
// for less than an earlier one changes nothing.
func TestTrimRepNeverOpensAHole(t *testing.T) {
	ci := NewChannelIndex(PublishImmediately, trimsRetention())
	for _, n := range []uint64{1, 2, 3, 5, 6, 7, 9} {
		ci.Commit(trimVideo, trimSeg(trimVideo, n, 0))
	}
	// 4 is not held, and 8 is a hole above: the prefix 1..3 goes.
	if got := ci.TrimRep(trimVideo, 4); !slices.Equal(got, trimPaths(trimVideo, 1, 2, 3)) {
		t.Errorf("through 4 removed %v", got)
	}
	if got := heldNos(ci, trimVideo); !slices.Equal(got, []uint64{5, 6, 7, 9}) {
		t.Errorf("holds %v, want 5 6 7 9", got)
	}
	if got := ci.FindRep("p0", "0", "v0").LetGo(); got != 3 {
		t.Errorf("letGo = %d, want 3: 4 was never held, not let go", got)
	}
	// Through 7 takes 5, 6 and 7 together, not only 6 or 7.
	if got := ci.TrimRep(trimVideo, 7); !slices.Equal(got, trimPaths(trimVideo, 5, 6, 7)) {
		t.Errorf("through 7 removed %v", got)
	}
	if got := heldNos(ci, trimVideo); !slices.Equal(got, []uint64{9}) {
		t.Errorf("holds %v, want 9", got)
	}
	// Asking for less changes nothing, and does not move what is let go back.
	since, _ := ci.RetainedSince("p0")
	if got := ci.TrimRep(trimVideo, 2); got != nil {
		t.Errorf("trimming through 2 again removed %v", got)
	}
	if got := ci.FindRep("p0", "0", "v0").LetGo(); got != 7 {
		t.Errorf("letGo = %d, want 7", got)
	}
	if again, _ := ci.RetainedSince("p0"); again != since {
		t.Errorf("RetainedSince moved from %v to %v", since, again)
	}
}

// Untimed segments are removed and let go like any other.
func TestTrimRepLetsGoUntimedSegments(t *testing.T) {
	ci := NewChannelIndex(PublishImmediately, trimsRetention())
	text := RepRef{PeriodID: "p0", ASID: "2", RepID: "t0", MediaType: MediaText}
	for n := uint64(1); n <= 6; n++ {
		s := SegmentState{SegNo: n, Path: trimPath(text, n)} // no timescale, no times
		if n >= 4 {
			s = trimSeg(text, n, 0)
		}
		ci.Commit(text, s)
	}
	got := ci.TrimRep(text, 3)
	if !slices.Equal(got, trimPaths(text, 1, 2, 3)) {
		t.Errorf("removed %v, want the three untimed files", got)
	}
	if l := ci.FindRep("p0", "2", "t0").LetGo(); l != 3 {
		t.Errorf("letGo = %d, want 3: untimed numbers are let go too", l)
	}
	// The first kept timed segment, 4, starts at 6 s.
	checkSince(t, ci, "p0", 6, true)

	// Only untimed segments left: nothing says where history starts, so
	// the period keeps what it said.
	untimed := RepRef{PeriodID: "p1", ASID: "2", RepID: "t0", MediaType: MediaText}
	for n := uint64(1); n <= 3; n++ {
		ci.Commit(untimed, SegmentState{SegNo: n, Path: trimPath(untimed, n)})
	}
	if got := ci.TrimRep(untimed, 1); !slices.Equal(got, trimPaths(untimed, 1)) {
		t.Errorf("removed %v", got)
	}
	checkSince(t, ci, "p1", 0, true)
}

// A period's history starts at the earliest first kept start of its
// representations: tracks that disagree keep more. A whole period gone is
// +Inf, an emptied representation stays in the index, and the Timeline still
// lists the period with its range.
func TestTrimRepRecordsWhereEachPeriodStarts(t *testing.T) {
	ci := trimIndex(t, 1, 10)
	other := RepRef{PeriodID: "p1", ASID: "0", RepID: "v0", MediaType: MediaVideo}
	for n := uint64(1); n <= 3; n++ {
		ci.Commit(other, trimSeg(other, n, 100))
	}

	// Video starts at 8 s after this; audio still starts at 0.5 s.
	ci.TrimRep(trimVideo, 4)
	checkSince(t, ci, "p0", 0.5, true)
	// Audio, trimmed further, starts at 12.5 s: the period starts at the
	// video's 8 s, the earlier of the two.
	ci.TrimRep(trimAudio, 6)
	checkSince(t, ci, "p0", 8, true)
	// An untouched period drops nothing; an unknown one cannot be told.
	checkSince(t, ci, "p1", 0, true)
	checkSince(t, ci, "nowhere", 0, false)

	// Video goes entirely: audio alone decides.
	ci.TrimRep(trimVideo, 10)
	checkSince(t, ci, "p0", 12.5, true)
	if rep := ci.FindRep("p0", "0", "v0"); rep == nil || len(rep.Held()) != 0 {
		t.Fatalf("the emptied video representation is gone or not empty: %v", rep)
	}
	// Then audio: the whole period is gone.
	if got := ci.TrimRep(trimAudio, 10); !slices.Equal(got, trimPaths(trimAudio, 7, 8, 9, 10)) {
		t.Errorf("audio removed %v", got)
	}
	checkSince(t, ci, "p0", math.Inf(1), true)
	checkSince(t, ci, "p1", 0, true)

	tl := ci.Timeline("v0", []string{"p0", "p1"})
	if got, want := timelineString(tl), "p0[1..10 [] [] ] p1[1..3 [1 2 3] [] ]"; got != want {
		t.Errorf("timeline %s, want %s", got, want)
	}
	if ids := ci.PeriodIDs(); len(ids) != 2 {
		t.Errorf("periods %v, want p0 and p1", ids)
	}
}

// An index that does not Trim cannot be trimmed: TrimRep does nothing and
// reports no files, so nothing it is given deletes a recording.
func TestTrimRepRefusesAnIndexThatDoesNotTrim(t *testing.T) {
	for _, tc := range []struct {
		name string
		ret  Retention
	}{
		{"unbounded", Retention{}},
		{"bounded window", Retention{Bounded: true, DeleteExpired: true}},
		{"bounded and trimming", Retention{Bounded: true, Trims: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci := NewChannelIndex(PublishImmediately, tc.ret)
			for n := uint64(1); n <= 5; n++ {
				ci.Commit(trimVideo, trimSeg(trimVideo, n, 0))
			}
			before := heldNos(ci, trimVideo)
			if got := ci.TrimRep(trimVideo, 3); got != nil {
				t.Errorf("removed %v", got)
			}
			if got := heldNos(ci, trimVideo); !slices.Equal(got, before) {
				t.Errorf("holds %v, was %v", got, before)
			}
			if got := ci.FindRep("p0", "0", "v0").LetGo(); got != 0 {
				t.Errorf("letGo = %d", got)
			}
		})
	}
	// A representation the index does not know is not created.
	ci := NewChannelIndex(PublishImmediately, trimsRetention())
	if got := ci.TrimRep(trimVideo, 3); got != nil || len(ci.PeriodIDs()) != 0 {
		t.Errorf("trimming an unknown representation removed %v and left periods %v", got, ci.PeriodIDs())
	}
}

// Readers see a trim whole: a trim racing the reads the server makes loses
// nothing it should keep (run under -race).
func TestTrimRepRacesReaders(t *testing.T) {
	ci := trimIndex(t, 1, 200)
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				ci.Timeline("v0", nil)
				ci.Snapshot()
				ci.RetainedSince("p0")
				ci.PublishedSegmentPath("p0", "v0", 150)
			}
		}()
	}
	for n := uint64(10); n <= 100; n += 10 {
		ci.TrimRep(trimVideo, n)
		ci.TrimRep(trimAudio, n)
	}
	close(stop)
	wg.Wait()
	if got := heldNos(ci, trimVideo); !slices.Equal(got, span(101, 200)) {
		t.Errorf("video holds %d segments from %v, want 101..200", len(got), got[:min(1, len(got))])
	}
}
