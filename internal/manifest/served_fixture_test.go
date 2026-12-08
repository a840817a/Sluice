package manifest

import (
	"strconv"
	"testing"

	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/index/indextest"
)

// span is the segment numbers first..last of a track in a fixture. skew moves
// the start of every segment in it, so that numbers can run on across a gap
// in time.
type span struct {
	first, last uint64
	skew        int64
}

// track is the segments one Representation of a fixture holds: numbers per
// span, each dur ticks long at timescale, starting at
// base + (number-1)*dur + skew.
type track struct {
	periodID, asID, repID, mediaType string
	timescale                        uint32
	dur                              int64
	base                             int64
	spans                            []span
	untimed                          bool // segments carry no timescale and no end, as a source that never timed them
}

func (tr track) ref() index.RepRef {
	return index.RepRef{PeriodID: tr.periodID, ASID: tr.asID, RepID: tr.repID, MediaType: tr.mediaType}
}

func (tr track) segs() []indextest.Seg {
	var states []index.SegmentState
	for _, sp := range tr.spans {
		for n := sp.first; n <= sp.last; n++ {
			start := tr.base + int64(n-1)*tr.dur + sp.skew
			state := index.SegmentState{
				SegNo: n, StartPTS: start, EndPTS: start + tr.dur, Timescale: tr.timescale,
				Path: "/data/ch1/" + tr.repID + "/" + strconv.FormatUint(n, 10) + ".m4s",
			}
			if tr.untimed {
				state.EndPTS, state.Timescale = 0, 0
			}
			states = append(states, state)
		}
	}
	return indextest.Segs(tr.ref(), states...)
}

// nos is the spans of consecutive numbers a..b, c..d, ... given as pairs.
func nos(pairs ...uint64) []span {
	var out []span
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, span{first: pairs[i], last: pairs[i+1]})
	}
	return out
}

// Fixture tracks. Video and audio share a 2 s segment length, so the A/V
// barrier pairs them by number.
func video(periodID, repID string, spans []span) track {
	return track{periodID: periodID, asID: "0", repID: repID, mediaType: index.MediaVideo, timescale: 90000, dur: 180000, spans: spans}
}

func audio(periodID, repID string, spans []span) track {
	return track{periodID: periodID, asID: "1", repID: repID, mediaType: index.MediaAudio, timescale: 48000, dur: 96000, spans: spans}
}

func text(periodID, repID string, spans []span) track {
	return track{periodID: periodID, asID: "2", repID: repID, mediaType: index.MediaText, timescale: 1000, dur: 2000, spans: spans}
}

// at starts the first segment of every track sec seconds in, as a live
// stream's timestamps do, so that a presentationTimeOffset is not zero.
func at(sec int64, tracks ...track) []track {
	out := make([]track, len(tracks))
	for i, tr := range tracks {
		tr.base = sec * int64(tr.timescale)
		out[i] = tr
	}
	return out
}

// publish commits every track into a fresh index under policy and returns its
// snapshot. It fails the test if the policy held a segment back.
func publish(t testing.TB, policy index.PublishPolicy, tracks ...track) index.Snapshot {
	t.Helper()
	ci := index.NewChannelIndex(policy, index.Retention{})
	var segs []indextest.Seg
	for _, tr := range tracks {
		segs = append(segs, tr.segs()...)
	}
	indextest.Publish(t, ci, segs...)
	return ci.Snapshot()
}

// commit commits every track into a fresh index under policy, without
// requiring that the policy publishes all of it: a segment the A/V barrier
// holds back stays unpublished. Every AdaptationSet exists before the first
// commit, as ingest creates them, or the barrier would publish the first
// track's segments for want of another track to wait for.
func commit(policy index.PublishPolicy, tracks ...track) *index.ChannelIndex {
	ci := index.NewChannelIndex(policy, index.Retention{})
	for _, tr := range tracks {
		ci.Period(tr.periodID).AS(tr.asID).SetMediaType(tr.mediaType)
	}
	for _, tr := range tracks {
		for _, s := range tr.segs() {
			ci.Commit(s.Ref, s.State)
		}
	}
	return ci
}
