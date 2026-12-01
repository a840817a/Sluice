package mpd

import (
	"testing"
	"time"
)

// Segment counts are derived entirely from origin manifest numbers. A manifest
// that asks for billions of segments must be truncated rather than allocated,
// otherwise one bad channel OOMs the process and takes every other channel with
// it. These cases all complete instantly when the cap holds and hang or exhaust
// memory when it does not.
//
// Each case also pins the truncation flag, which is what tells the admin UI that
// a segment total is a floor and that a percentage or ETA derived from it would
// be wrong — and wrong in the reassuring direction.
func TestSegmentNumbersAreBounded(t *testing.T) {
	t.Run("absurd timeShiftBufferDepth on a live stream", func(t *testing.T) {
		p := &ParsedMPD{
			Type:                  PresentationDynamic,
			AvailabilityStartTime: time.Now().Add(-24 * time.Hour),
			TimeShiftBufferDepth:  100_000 * time.Hour,
		}
		period := &ParsedPeriod{}
		tmpl := &ParsedSegmentTemplate{
			Timescale: 1, Duration: 1, StartNumber: 1, Media: "$Number$.m4s",
		}

		refs, truncated := segmentNumbers(p, period, tmpl, time.Now())
		if uint64(len(refs)) > maxSegmentsPerPass {
			t.Errorf("got %d segments, want at most %d", len(refs), maxSegmentsPerPass)
		}
		// This case is held down by elapsed wall-clock time, not by the cap:
		// liveWindow derives the count from now-AvailabilityStartTime
		// (~86,400 one-second segments for a 24h-old AST) and the huge
		// timeShiftBufferDepth only ever clamps that number downwards. So the cap
		// is never reached and the total is exact — a live stream gets no total
		// anyway, but flagging it capped here would be a false positive.
		if truncated {
			t.Error("truncated = true, but the elapsed-time bound applied, not the cap")
		}
	})

	t.Run("static period long enough to overflow memory", func(t *testing.T) {
		p := &ParsedMPD{Type: PresentationStatic}
		period := &ParsedPeriod{Duration: 1_000_000 * time.Hour}
		tmpl := &ParsedSegmentTemplate{
			Timescale: 90000, Duration: 90000, StartNumber: 1, Media: "$Number$.m4s",
		}

		refs, truncated := segmentNumbers(p, period, tmpl, time.Now())
		if uint64(len(refs)) > maxSegmentsPerPass {
			t.Errorf("got %d segments, want at most %d", len(refs), maxSegmentsPerPass)
		}
		if !truncated {
			t.Error("truncated = false, want true when the cap was applied")
		}
		// A static MPD is fetched from its start: the cut keeps the oldest.
		if len(refs) > 0 && refs[0].segNo != 1 {
			t.Errorf("first segment %d, want 1", refs[0].segNo)
		}
	})

	t.Run("startNumber 0 with a sub-tick period does not run away", func(t *testing.T) {
		p := &ParsedMPD{Type: PresentationStatic}
		period := &ParsedPeriod{Duration: time.Microsecond}
		tmpl := &ParsedSegmentTemplate{
			Timescale: 1000, Duration: 1, StartNumber: 0, Media: "$Number$.m4s",
		}

		refs, truncated := segmentNumbers(p, period, tmpl, time.Now())
		if len(refs) != 0 {
			t.Errorf("got %d segments for an empty period, want 0", len(refs))
		}
		// An empty period is not a truncated one: there was nothing to cut.
		if truncated {
			t.Error("truncated = true for an empty period, want false")
		}
	})

	t.Run("SegmentTimeline with a huge repeat count", func(t *testing.T) {
		p := &ParsedMPD{Type: PresentationStatic}
		period := &ParsedPeriod{}
		tmpl := &ParsedSegmentTemplate{
			Timescale: 90000, StartNumber: 1, Media: "$Time$.m4s",
			Timeline: []SegmentTimelineEntry{
				{T: 0, D: 90000, R: 100_000_000_000},
			},
		}

		refs, truncated := segmentNumbers(p, period, tmpl, time.Now())
		if uint64(len(refs)) > maxSegmentsPerPass {
			t.Errorf("got %d segments, want at most %d", len(refs), maxSegmentsPerPass)
		}
		if !truncated {
			t.Error("truncated = false, want true when the cap was applied")
		}
		if len(refs) > 0 && (refs[0].segNo != 1 || refs[0].segTime != 0) {
			t.Errorf("first segment %d at %d, want 1 at 0", refs[0].segNo, refs[0].segTime)
		}
	})

	t.Run("open-ended S over a static period long enough to overflow memory", func(t *testing.T) {
		p := &ParsedMPD{Type: PresentationStatic}
		period := &ParsedPeriod{Duration: 1_000_000 * time.Hour}
		tmpl := &ParsedSegmentTemplate{
			Timescale: 90000, StartNumber: 1, Media: "$Time$.m4s",
			Timeline: []SegmentTimelineEntry{{T: 0, D: 90000, R: -1}},
		}

		refs, truncated := segmentNumbers(p, period, tmpl, time.Now())
		if uint64(len(refs)) != maxSegmentsPerPass {
			t.Errorf("got %d segments, want %d", len(refs), maxSegmentsPerPass)
		}
		if !truncated {
			t.Error("truncated = false, want true when the cap was applied")
		}
	})

	t.Run("repeat counts summed across entries stay capped", func(t *testing.T) {
		p := &ParsedMPD{Type: PresentationStatic}
		period := &ParsedPeriod{}
		tl := make([]SegmentTimelineEntry, 50)
		for i := range tl {
			tl[i] = SegmentTimelineEntry{D: 90000, R: 1_000_000}
		}
		tmpl := &ParsedSegmentTemplate{
			Timescale: 90000, StartNumber: 1, Media: "$Time$.m4s", Timeline: tl,
		}

		refs, truncated := segmentNumbers(p, period, tmpl, time.Now())
		if uint64(len(refs)) > maxSegmentsPerPass {
			t.Errorf("got %d segments, want at most %d", len(refs), maxSegmentsPerPass)
		}
		if !truncated {
			t.Error("truncated = false, want true when the cap was applied")
		}
	})
}

// A live window longer than the cap keeps its newest segments, the live
// edge, not its oldest: discovery drops what it has already enqueued and
// lists the same cut on every pass, so a cut that kept the oldest would
// leave the gateway behind the live edge by the rest of the window for as
// long as the stream runs.
func TestCappedLiveWindowKeepsTheLiveEdge(t *testing.T) {
	const complete = 150_000 // one-second segments ended since AST
	ast := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := ast.Add(complete * time.Second)
	p := &ParsedMPD{
		Type:                  PresentationDynamic,
		AvailabilityStartTime: ast,
		TimeShiftBufferDepth:  200_000 * time.Second,
	}
	for name, tmpl := range map[string]*ParsedSegmentTemplate{
		"duration": {Timescale: 1, Duration: 1, StartNumber: 1, Media: "$Number$.m4s"},
		"open-ended timeline": {Timescale: 1, StartNumber: 1, Media: "$Time$.m4s",
			Timeline: []SegmentTimelineEntry{{T: 0, D: 1, R: -1}}},
		"finite timeline": {Timescale: 1, StartNumber: 1, Media: "$Time$.m4s",
			Timeline: []SegmentTimelineEntry{{T: 0, D: 1, R: 99_999}, {D: 1, R: complete - 100_001}}},
	} {
		t.Run(name, func(t *testing.T) {
			refs, truncated := segmentNumbers(p, &ParsedPeriod{}, tmpl, now)
			if !truncated {
				t.Error("truncated = false, want true when the cap was applied")
			}
			if uint64(len(refs)) != maxSegmentsPerPass {
				t.Fatalf("got %d segments, want %d", len(refs), maxSegmentsPerPass)
			}
			first, last := refs[0], refs[len(refs)-1]
			if want := uint64(complete - maxSegmentsPerPass + 1); first.segNo != want {
				t.Errorf("first segment %d, want %d", first.segNo, want)
			}
			if last.segNo != complete {
				t.Errorf("last segment %d, want %d, the live edge", last.segNo, complete)
			}
			if tmpl.Duration == 0 && last.segTime != complete-1 {
				t.Errorf("last segment time %d, want %d", last.segTime, complete-1)
			}
		})
	}
}

// A normal manifest must be entirely unaffected by the cap. This is the case that
// matters most for the progress UI: if an ordinary asset were flagged as
// truncated, every channel would silently lose its percentage and its ETA.
func TestSegmentNumbersNormalManifestUncapped(t *testing.T) {
	p := &ParsedMPD{Type: PresentationStatic}
	period := &ParsedPeriod{Duration: 40 * time.Second}
	tmpl := &ParsedSegmentTemplate{
		Timescale: 90000, Duration: 4 * 90000, StartNumber: 1, Media: "$Number$.m4s",
	}

	refs, truncated := segmentNumbers(p, period, tmpl, time.Now())
	if len(refs) != 10 {
		t.Fatalf("got %d segments, want 10", len(refs))
	}
	if truncated {
		t.Error("truncated = true for a 10-segment manifest, want false")
	}
	for i, r := range refs {
		if r.segNo != uint64(i+1) {
			t.Errorf("refs[%d].segNo = %d, want %d", i, r.segNo, i+1)
		}
	}
}
