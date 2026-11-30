package channel

import (
	"fmt"
	"slices"
	"testing"

	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/index/indextest"
	"github.com/a840817a/sluice/internal/queue"
)

// A VOD of a channel that deleted what it aged out holds nothing before
// the oldest segment it publishes of an AdaptationSet, so a segment
// withheld more than a ring before then is not fetched into it: it would
// come back alone before a gap. One closer may have been withheld before
// the first one stored and is kept, as are those past the newest one, what
// the VOD lacks. An AdaptationSet the VOD publishes nothing of is judged by
// its period, and a period it publishes nothing of is not judged.
func TestBeforeVOD(t *testing.T) {
	ci := index.NewChannelIndex(index.PublishImmediately, index.Retention{})
	seg := func(n uint64) index.SegmentState {
		return index.SegmentState{SegNo: n, StartPTS: int64(n) * 2, EndPTS: int64(n)*2 + 2, Timescale: 1}
	}
	indextest.Publish(t, ci, indextest.Segs(index.RepRef{PeriodID: "p", ASID: "0", RepID: "v", MediaType: index.MediaVideo}, seg(500), seg(501))...)
	indextest.Publish(t, ci, indextest.Segs(index.RepRef{PeriodID: "p", ASID: "1", RepID: "a", MediaType: index.MediaAudio}, seg(400))...)
	task := func(period, as string, n uint64) *queue.SegmentTask {
		return &queue.SegmentTask{PeriodID: period, ASID: as, RepID: "r", SegNo: n}
	}
	withheld := []*queue.SegmentTask{
		task("p", "0", 10), task("p", "0", 379), task("p", "0", 380), task("p", "0", 600),
		task("p", "1", 279), task("p", "1", 280),
		task("p", "2", 279), task("p", "2", 300),
		task("gone", "0", 5),
	}
	inside, outside := beforeVOD(withheld, ci.Snapshot())
	key := func(ts []*queue.SegmentTask) []string {
		var out []string
		for _, t := range ts {
			out = append(out, fmt.Sprintf("%s/%s/%d", t.PeriodID, t.ASID, t.SegNo))
		}
		return out
	}
	if got, want := key(inside), []string{"p/0/380", "p/0/600", "p/1/280", "p/2/300", "gone/0/5"}; !slices.Equal(got, want) {
		t.Errorf("inside = %v, want %v", got, want)
	}
	if got, want := key(outside), []string{"p/0/10", "p/0/379", "p/1/279", "p/2/279"}; !slices.Equal(got, want) {
		t.Errorf("outside = %v, want %v", got, want)
	}
}
