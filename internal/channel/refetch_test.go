package channel

import (
	"maps"
	"testing"

	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/index/indextest"
)

// What a VOD publishes of a period starts at its earliest published
// segment of any AdaptationSet, in seconds of the track clock: the start
// the registry judges withheld segments against. A period with nothing
// published is absent, so its withheld segments are skipped, not dropped.
func TestVODStarts(t *testing.T) {
	ci := index.NewChannelIndex(index.PublishImmediately, index.Retention{})
	seg := func(n uint64, start, ts int64) index.SegmentState {
		return index.SegmentState{SegNo: n, StartPTS: start, EndPTS: start + 2*ts, Timescale: uint32(ts)}
	}
	// Period p: video from 100 s, audio from 98 s on another clock rate.
	indextest.Publish(t, ci, indextest.Segs(index.RepRef{PeriodID: "p", ASID: "0", RepID: "v", MediaType: index.MediaVideo},
		seg(50, 100*90000, 90000), seg(51, 102*90000, 90000))...)
	indextest.Publish(t, ci, indextest.Segs(index.RepRef{PeriodID: "p", ASID: "1", RepID: "a", MediaType: index.MediaAudio},
		seg(49, 98*48000, 48000), seg(50, 100*48000, 48000))...)
	// Period q: one representation from 7 s.
	indextest.Publish(t, ci, indextest.Segs(index.RepRef{PeriodID: "q", ASID: "0", RepID: "v", MediaType: index.MediaVideo},
		seg(4, 7*1000, 1000))...)

	got := vodStarts(ci.Snapshot())
	want := map[string]float64{"p": 98, "q": 7}
	if !maps.Equal(got, want) {
		t.Errorf("vodStarts = %v, want %v", got, want)
	}
}
