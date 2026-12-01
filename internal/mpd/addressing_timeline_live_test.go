package mpd

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

// liveTimelineMPD is a dynamic MPD whose availabilityStartTime is
// 2026-01-01T00:00:00Z and whose window is six seconds, with one video
// Representation addressed by a SegmentTemplate at timescale 1000 that has
// templateAttrs and the S elements timeline.
func liveTimelineMPD(templateAttrs, timeline string) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic" minBufferTime="PT2S"
     availabilityStartTime="2026-01-01T00:00:00Z" timeShiftBufferDepth="PT6S">
  <Period id="p0" start="PT0S">
    <AdaptationSet mimeType="video/mp4">
      <Representation id="v0" bandwidth="1">
        <SegmentTemplate timescale="1000" %s initialization="init.mp4" media="$Number$-$Time$.m4s">
          <SegmentTimeline>%s</SegmentTimeline>
        </SegmentTemplate>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`, templateAttrs, timeline)
}

// A SegmentTimeline whose last S repeats without end (@r="-1") lists, in a
// dynamic MPD, the segments of the window that ends at the live edge. Like a
// SegmentTemplate@duration, the window is the newest ceil(TSBD/d) segments
// that have ended by now-availabilityStartTime: one still in progress is
// not yet available. A segment's media time is S@t + k*S@d,
// its presentation time that less presentationTimeOffset, and its number
// counts up from startNumber across every S.
func TestDynamicOpenEndedTimelineFollowsLiveEdge(t *testing.T) {
	type at struct {
		elapsed time.Duration
		numbers []uint64
		times   []uint64
	}
	for _, tc := range []struct {
		name          string
		templateAttrs string
		timeline      string
		at            []at
	}{
		{
			name:     "single S at t=0",
			timeline: `<S t="0" d="2000" r="-1"/>`,
			at: []at{
				{time.Second, nil, nil},
				{3 * time.Second, []uint64{1}, []uint64{0}},
				{10 * time.Second, []uint64{3, 4, 5}, []uint64{4000, 6000, 8000}},
				{30 * time.Second, []uint64{13, 14, 15}, []uint64{24000, 26000, 28000}},
				{31 * time.Second, []uint64{13, 14, 15}, []uint64{24000, 26000, 28000}},
			},
		},
		{
			name:     "S@t past zero",
			timeline: `<S t="4000" d="2000" r="-1"/>`,
			at: []at{
				{3 * time.Second, nil, nil},
				{5 * time.Second, nil, nil},
				{6 * time.Second, []uint64{1}, []uint64{4000}},
				{10 * time.Second, []uint64{1, 2, 3}, []uint64{4000, 6000, 8000}},
				{30 * time.Second, []uint64{11, 12, 13}, []uint64{24000, 26000, 28000}},
			},
		},
		{
			name:          "presentationTimeOffset equal to S@t",
			templateAttrs: `presentationTimeOffset="50000"`,
			timeline:      `<S t="50000" d="2000" r="-1"/>`,
			at: []at{
				{10 * time.Second, []uint64{3, 4, 5}, []uint64{54000, 56000, 58000}},
				{30 * time.Second, []uint64{13, 14, 15}, []uint64{74000, 76000, 78000}},
			},
		},
		{
			name:          "presentationTimeOffset past S@t",
			templateAttrs: `presentationTimeOffset="4000"`,
			timeline:      `<S t="0" d="2000" r="-1"/>`,
			at: []at{
				{10 * time.Second, []uint64{5, 6, 7}, []uint64{8000, 10000, 12000}},
				{30 * time.Second, []uint64{15, 16, 17}, []uint64{28000, 30000, 32000}},
			},
		},
		{
			name:     "finite S before the open-ended one",
			timeline: `<S t="0" d="1000" r="3"/><S d="2000" r="-1"/>`,
			at: []at{
				{5 * time.Second, []uint64{1, 2, 3, 4}, []uint64{0, 1000, 2000, 3000}},
				{8 * time.Second, []uint64{3, 4, 5, 6}, []uint64{2000, 3000, 4000, 6000}},
				{10 * time.Second, []uint64{5, 6, 7}, []uint64{4000, 6000, 8000}},
				{30 * time.Second, []uint64{15, 16, 17}, []uint64{24000, 26000, 28000}},
			},
		},
		{
			name:          "startNumber past one",
			templateAttrs: `startNumber="10"`,
			timeline:      `<S t="0" d="2000" r="-1"/>`,
			at: []at{
				{10 * time.Second, []uint64{12, 13, 14}, []uint64{4000, 6000, 8000}},
				{30 * time.Second, []uint64{22, 23, 24}, []uint64{24000, 26000, 28000}},
			},
		},
		{
			// An open-ended S that another S follows repeats up to that S's
			// start, wherever the live edge is.
			name:     "open-ended S followed by another",
			timeline: `<S t="0" d="2000" r="-1"/><S t="10000" d="2000" r="1"/>`,
			at: []at{
				{100 * time.Second, []uint64{1, 2, 3, 4, 5, 6, 7}, []uint64{0, 2000, 4000, 6000, 8000, 10000, 12000}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := firstAddressing(t, liveTimelineMPD(tc.templateAttrs, tc.timeline))
			ast := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			for _, w := range tc.at {
				now := ast.Add(w.elapsed)
				segs, _ := a.Segments(now)
				var numbers, times []uint64
				for _, s := range segs {
					numbers = append(numbers, s.Number)
					times = append(times, s.Time)
					if want := fmt.Sprintf("https://o.test/live/%d-%d.m4s", s.Number, s.Time); s.Media.URL != want {
						t.Errorf("at AST+%v segment %d URL = %q, want %q", w.elapsed, s.Number, s.Media.URL, want)
					}
				}
				if !slices.Equal(numbers, w.numbers) || !slices.Equal(times, w.times) {
					t.Errorf("at AST+%v Segments numbers %v times %v, want %v times %v",
						w.elapsed, numbers, times, w.numbers, w.times)
				}
				top, ok := a.HighestListed(now)
				if len(w.numbers) == 0 {
					if ok {
						t.Errorf("at AST+%v HighestListed = %d, want none", w.elapsed, top)
					}
				} else if want := w.numbers[len(w.numbers)-1]; !ok || top != want {
					t.Errorf("at AST+%v HighestListed = %d, %v; want %d", w.elapsed, top, ok, want)
				}
			}
		})
	}
}

// liveEdgeMPD is a dynamic MPD whose availabilityStartTime is ast and whose
// window is twenty seconds, with one video Representation addressed by
// template, a SegmentTemplate at timescale 1000.
func liveEdgeMPD(ast, template string) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic" minBufferTime="PT2S"
     availabilityStartTime="%s" timeShiftBufferDepth="PT20S">
  <Period id="p0" start="PT0S">
    <AdaptationSet mimeType="video/mp4">
      <Representation id="v0" bandwidth="1">
        %s
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`, ast, template)
}

// A SegmentTemplate@duration and a SegmentTimeline whose S repeats without
// end place the live edge at the same instant, to the sub-second: with an
// availabilityStartTime half a second past a whole second, both list the
// same newest complete segment on either side of a segment boundary.
func TestLiveEdgeIsPlacedToTheSubSecond(t *testing.T) {
	const ast = "2026-01-01T00:00:00.5Z"
	dur := firstAddressing(t, liveEdgeMPD(ast,
		`<SegmentTemplate timescale="1000" duration="2000" startNumber="1" initialization="init.mp4" media="$Number$.m4s"/>`))
	tl := firstAddressing(t, liveEdgeMPD(ast,
		`<SegmentTemplate timescale="1000" startNumber="1" initialization="init.mp4" media="$Number$-$Time$.m4s">
          <SegmentTimeline><S t="0" d="2000" r="-1"/></SegmentTimeline>
        </SegmentTemplate>`))
	start := time.Date(2026, 1, 1, 0, 0, 0, 500_000_000, time.UTC)
	for _, tc := range []struct {
		elapsed time.Duration
		top     uint64
	}{
		// 9.7 s in, segment 4 (6-8 s) is the newest complete.
		{9700 * time.Millisecond, 4},
		{10 * time.Second, 5},
		{10300 * time.Millisecond, 5},
	} {
		now := start.Add(tc.elapsed)
		for name, a := range map[string]*Addressing{"duration": dur, "timeline": tl} {
			if top, ok := a.HighestListed(now); !ok || top != tc.top {
				t.Errorf("%s at AST+%v HighestListed = %d, %v; want %d", name, tc.elapsed, top, ok, tc.top)
			}
		}
	}
}
