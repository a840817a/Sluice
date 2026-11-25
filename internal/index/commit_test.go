package index

import "testing"

// Commit reports whether the segment was new and how many segments it made
// visible, under the policy the index was built with. An audio AdaptationSet
// that has no segment yet holds the A/V barrier; PublishImmediately ignores
// it, as an HLS track must not wait for its peer.
func TestCommitPublishesUnderTheIndexPolicy(t *testing.T) {
	video := RepRef{PeriodID: "p", ASID: "0", RepID: "v0", MediaType: MediaVideo}
	audio := RepRef{PeriodID: "p", ASID: "1", RepID: "a0", MediaType: MediaAudio}
	seg := SegmentState{SegNo: 1, StartPTS: 0, EndPTS: 90000, Timescale: 90000}

	t.Run("A/V barrier", func(t *testing.T) {
		ci := NewChannelIndex(PublishAVBarrier, Retention{})
		ci.Period("p").AS("1").SetMediaType(MediaAudio)
		if got := ci.Commit(video, 8, seg); !got.New || got.Published != 0 {
			t.Errorf("video before its audio = %+v, want new and nothing published", got)
		}
		if got := ci.Commit(video, 8, seg); got.New {
			t.Errorf("recommitting segment 1 = %+v, want it reported as not new", got)
		}
		if got := ci.Commit(audio, 8, seg); !got.New || got.Published != 2 {
			t.Errorf("the matching audio = %+v, want new and both segments published", got)
		}
	})
	t.Run("immediately", func(t *testing.T) {
		ci := NewChannelIndex(PublishImmediately, Retention{})
		ci.Period("p").AS("1").SetMediaType(MediaAudio)
		if got := ci.Commit(video, 8, seg); !got.New || got.Published != 1 {
			t.Errorf("video before its audio = %+v, want new and published", got)
		}
		if got := ci.Commit(video, 8, seg); got.New {
			t.Errorf("recommitting segment 1 = %+v, want it reported as not new", got)
		}
	})
}

// A segment still in the ring is held whatever its status, Expired included,
// and the list comes back in SegNo order however the segments arrived.
func TestHeldCountsEveryStatus(t *testing.T) {
	ci := NewChannelIndex(PublishImmediately, Retention{})
	ref := RepRef{PeriodID: "p", ASID: "0", RepID: "v", MediaType: MediaVideo}
	publishAll(t, ci, ref,
		SegmentState{SegNo: 3, EndPTS: 3, Timescale: 1, IV: []byte{9}},
		SegmentState{SegNo: 1, EndPTS: 1, Timescale: 1},
	)
	rep := ci.FindRep("p", "0", "v")
	rep.ExpireOlderThan(2)
	rep.commit(SegmentState{SegNo: 2, EndPTS: 2, Timescale: 1})

	got := rep.Held()
	want := []struct {
		no     uint64
		status SegmentStatus
	}{{1, StatusExpired}, {2, StatusCommitted}, {3, StatusPublished}}
	if len(got) != len(want) {
		t.Fatalf("Held = %+v, want all three segments", got)
	}
	for i, w := range want {
		if got[i].SegNo != w.no || got[i].Status != w.status {
			t.Errorf("Held[%d] = seg %d status %v, want seg %d status %v", i, got[i].SegNo, got[i].Status, w.no, w.status)
		}
	}
	got[2].IV[0] = 0
	if rep.Held()[2].IV[0] != 9 {
		t.Error("writing to a returned IV changed the index")
	}
}
