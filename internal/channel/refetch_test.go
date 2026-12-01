package channel

import (
	"fmt"
	"slices"
	"testing"

	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/index/indextest"
	"github.com/a840817a/sluice/internal/queue"
)

// A VOD of a channel that deleted what it aged out holds, of a period, what
// it publishes and the withheld segments that adjoin it by media time,
// directly or through each other: those withheld before the first segment
// stored, past the last, or in a gap. An older block is not fetched into
// it: it would come back alone before a gap. A period the VOD holds
// nothing of cannot be judged, and is skipped, neither fetched nor
// forgotten. Time decides, not segment numbers, which AdaptationSets
// count differently, so an AdaptationSet the VOD publishes nothing of is
// judged by the period's other ones.
func TestBeforeVOD(t *testing.T) {
	ci := index.NewChannelIndex(index.PublishImmediately, index.Retention{})
	var video []index.SegmentState
	for n := uint64(50); n <= 55; n++ {
		video = append(video, index.SegmentState{SegNo: n, StartPTS: int64(2 * n), EndPTS: int64(2*n + 2), Timescale: 1})
	}
	indextest.Publish(t, ci, indextest.Segs(index.RepRef{PeriodID: "p", ASID: "0", RepID: "v", MediaType: index.MediaVideo}, video...)...)

	type when struct{ start, end float64 }
	spans := map[string]when{}
	task := func(period, as string, n uint64, start, end float64) *queue.SegmentTask {
		t := &queue.SegmentTask{PeriodID: period, ASID: as, RepID: "r" + as, SegNo: n}
		if end > 0 {
			spans[t.Key()] = when{start, end}
		}
		return t
	}
	span := func(t *queue.SegmentTask) (float64, float64, bool) {
		w, ok := spans[t.Key()]
		return w.start, w.end, ok
	}
	audio := func(n uint64) *queue.SegmentTask {
		return task("p", "1", n, 2.048*float64(n-1), 2.048*float64(n))
	}
	withheld := []*queue.SegmentTask{
		// Video: 30 is an old block; 48 and 49 lead up to 50, 47 of unknown
		// duration (start == end) before them; 60 trails.
		task("p", "0", 30, 60, 62), task("p", "0", 47, 94, 94), task("p", "0", 48, 96, 98), task("p", "0", 49, 98, 100), task("p", "0", 60, 120, 122),
		task("p", "0", 61, 0, 0),
		// Audio, all withheld, numbered lower than video for the same time.
		audio(10), audio(11), audio(49), audio(50), audio(54),
		task("gone", "0", 5, 10, 12),
	}
	inside, outside, skipped := beforeVOD(withheld, ci.Snapshot(), span)
	key := func(ts []*queue.SegmentTask) []string {
		var out []string
		for _, t := range ts {
			out = append(out, fmt.Sprintf("%s/%s/%d", t.PeriodID, t.ASID, t.SegNo))
		}
		return out
	}
	if got, want := key(inside), []string{"p/0/47", "p/0/48", "p/0/49", "p/0/60", "p/0/61", "p/1/49", "p/1/50", "p/1/54"}; !slices.Equal(got, want) {
		t.Errorf("inside = %v, want %v", got, want)
	}
	if got, want := key(outside), []string{"p/0/30", "p/1/10", "p/1/11"}; !slices.Equal(got, want) {
		t.Errorf("outside = %v, want %v", got, want)
	}
	if got, want := key(skipped), []string{"gone/0/5"}; !slices.Equal(got, want) {
		t.Errorf("skipped = %v, want %v", got, want)
	}
}
