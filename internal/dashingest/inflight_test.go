package dashingest

import (
	"context"
	"testing"

	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/index/indextest"
)

// A segment still downloading when the next MPD arrives must not be queued a
// second time, even once a later segment has been stored around it: the
// broker already holds that work, as an attempt in flight.
func TestASegmentInFlightIsNotQueuedAgain(t *testing.T) {
	ci := index.NewChannelIndex(index.PublishImmediately, index.Retention{})
	w, broker := newRestartWatcher(ci)
	w.processMPD(context.Background(), liveMPD(t, ast0, 1, 4), nil)

	var slow = broker.Pop()
	for a := broker.Pop(); a != nil; a = broker.Pop() {
		indextest.Publish(t, ci, indextest.Segs(index.RepRef{PeriodID: a.PeriodID, ASID: a.ASID, RepID: a.RepID}, index.SegmentState{SegNo: a.SegNo})...)
		a.Finish()
	}
	if slow == nil || slow.SegNo != 1 {
		t.Fatalf("first popped = %+v, want segment 1", slow)
	}

	w.processMPD(context.Background(), liveMPD(t, ast0, 1, 4), nil)
	if got := drain(broker); len(got) != 0 {
		t.Errorf("queued again while segment 1 is in flight: %v", got)
	}
	slow.Finish()
}
