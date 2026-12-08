package hlsout

import (
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/index"
)

// ServedVODCut says whether the VOD playlist lists fewer segments than are
// stored, and where it ends: the run Media renders, from its segments' own
// durations. A playlist of segments that carry no time is not reported.
func TestServedVODCut(t *testing.T) {
	untimed := func(segs []index.SegmentState) []index.SegmentState {
		for i := range segs {
			segs[i].Timescale, segs[i].EndPTS = 0, 0
		}
		return segs
	}
	period := func(id string, segs []index.SegmentState) index.TimelinePeriod {
		p := index.TimelinePeriod{PeriodID: id, Segments: segs}
		if len(segs) > 0 {
			p.First, p.Last = segs[0].SegNo, segs[len(segs)-1].SegNo
		}
		return p
	}
	join := func(parts ...[]index.SegmentState) []index.SegmentState {
		var out []index.SegmentState
		for _, p := range parts {
			out = append(out, p...)
		}
		return out
	}

	for _, tc := range []struct {
		name       string
		periods    []index.TimelinePeriod
		wantPeriod string // "" means not cut
		wantEnd    time.Duration
	}{
		{"no hole", []index.TimelinePeriod{period("p0", segRange(1, 9))}, "", 0},
		{"hole mid-run", []index.TimelinePeriod{period("p0", join(segRange(1, 3), segRange(7, 9)))}, "p0", 3 * time.Second},
		{"first segment missing is no hole", []index.TimelinePeriod{period("p0", segRange(3, 9))}, "", 0},
		{"hole in a later period", []index.TimelinePeriod{
			period("p0", segRange(1, 5)), period("p1", join(segRange(1, 2), segRange(4, 5)))}, "p1", 7 * time.Second},
		{"untimed with a hole", []index.TimelinePeriod{period("p0", untimed(join(segRange(1, 3), segRange(7, 9))))}, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cut, ok := ServedVODCut(tc.periods)
			if ok != (tc.wantPeriod != "") || cut.PeriodID != tc.wantPeriod || cut.End != tc.wantEnd {
				t.Errorf("ServedVODCut = %+v, %v; want period %q ending at %v", cut, ok, tc.wantPeriod, tc.wantEnd)
			}
		})
	}
}
