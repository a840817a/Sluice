package mpd

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

// twoPeriodMPD is an MPD of type typ whose availabilityStartTime is
// 2026-01-01T00:00:00Z and whose window is thirty seconds, with a first
// Period of no @duration that the second, at 20 s, ends. Its one video
// Representation is addressed by template, at timescale 1000.
func twoPeriodMPD(typ, template string) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="%s" minBufferTime="PT2S"
     availabilityStartTime="2026-01-01T00:00:00Z" timeShiftBufferDepth="PT30S"
     mediaPresentationDuration="PT40S">
  <Period id="p0" start="PT0S">
    <AdaptationSet mimeType="video/mp4">
      <Representation id="v0" bandwidth="1">
        %s
      </Representation>
    </AdaptationSet>
  </Period>
  <Period id="p1" start="PT20S">
    <AdaptationSet mimeType="video/mp4">
      <Representation id="v0" bandwidth="1">
        <SegmentTemplate timescale="1000" duration="2000" initialization="init.mp4" media="p1-$Number$.m4s"/>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`, typ, template)
}

// A SegmentTimeline whose last S repeats without end repeats it to the end
// of its Period (ISO/IEC 23009-1 5.3.9.6), here the next Period's start,
// as a SegmentTemplate@duration does: in a dynamic MPD the live edge going
// past that end lists no segment beyond it, and the window still ages the
// Period's segments out by the wall clock. A static MPD lists every segment
// up to that end.
func TestLiveSegmentsStopAtThePeriodEnd(t *testing.T) {
	templates := map[string]string{
		"timeline": `<SegmentTemplate timescale="1000" startNumber="1" initialization="init.mp4" media="$Number$.m4s">
          <SegmentTimeline><S t="0" d="2000" r="-1"/></SegmentTimeline>
        </SegmentTemplate>`,
		"duration": `<SegmentTemplate timescale="1000" duration="2000" startNumber="1" initialization="init.mp4" media="$Number$.m4s"/>`,
	}
	ast := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		typ     string
		elapsed time.Duration
		first   uint64
		last    uint64 // 0: no segment
	}{
		{"dynamic, live edge inside the Period", "dynamic", 10 * time.Second, 1, 5},
		{"dynamic, live edge past the Period end", "dynamic", 26 * time.Second, 1, 10},
		{"dynamic, window sliding past the Period end", "dynamic", 44 * time.Second, 8, 10},
		{"dynamic, window past the Period end", "dynamic", 60 * time.Second, 0, 0},
		{"static", "static", 0, 1, 10},
	} {
		for name, tmpl := range templates {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				a := firstAddressing(t, twoPeriodMPD(tc.typ, tmpl))
				segs, _ := a.Segments(ast.Add(tc.elapsed))
				var got, want []uint64
				for _, s := range segs {
					got = append(got, s.Number)
				}
				for n := tc.first; tc.last != 0 && n <= tc.last; n++ {
					want = append(want, n)
				}
				if !slices.Equal(got, want) {
					t.Errorf("Segments = %v, want %v", got, want)
				}
			})
		}
	}
}
