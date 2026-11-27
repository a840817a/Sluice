package channel

import (
	"testing"

	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/index/indextest"
)

// A segment only the full-history VOD index holds is served once the channel
// is VOD and not before: SegmentPath must follow the active index, not read
// the live one.
func TestHandleSegmentPathFollowsTheVODIndex(t *testing.T) {
	ref := index.RepRef{PeriodID: "p0", ASID: "0", RepID: "v0", MediaType: index.MediaVideo}
	pathed := func(segNo uint64) index.SegmentState {
		s := seg(segNo)
		s.Path = "/media/seg.m4s"
		return s
	}

	live := index.NewChannelIndex(index.PublishAVBarrier, index.Retention{})
	indextest.Publish(t, live, indextest.Segs(ref, pathed(1))...)
	vod := index.NewChannelIndex(index.PublishAVBarrier, index.Retention{})
	indextest.Publish(t, vod, indextest.Segs(ref, pathed(1), pathed(2))...)

	rt := newRuntime("c", Config{}, &ingestPipeline{index: live})
	rt.vodIndex.Store(vod)
	h := &Handle{rt: rt}

	if got := h.SegmentPath("p0", "v0", 2); got != "" {
		t.Errorf("live: SegmentPath of a segment only the VOD index holds = %q, want none", got)
	}
	if got := h.SegmentPath("p0", "v0", 1); got == "" {
		t.Error("live: SegmentPath of a live segment found nothing")
	}

	driveMode(t, rt, ModeVOD)
	if got := h.SegmentPath("p0", "v0", 2); got != "/media/seg.m4s" {
		t.Errorf("vod: SegmentPath = %q, want the VOD index's segment", got)
	}
}
