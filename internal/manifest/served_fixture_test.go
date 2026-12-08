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
// span, each dur ticks long at timescale, starting at (number-1)*dur + skew.
type track struct {
	periodID, asID, repID, mediaType string
	timescale                        uint32
	dur                              int64
	spans                            []span
}

func (tr track) ref() index.RepRef {
	return index.RepRef{PeriodID: tr.periodID, ASID: tr.asID, RepID: tr.repID, MediaType: tr.mediaType}
}

func (tr track) segs() []indextest.Seg {
	var states []index.SegmentState
	for _, sp := range tr.spans {
		for n := sp.first; n <= sp.last; n++ {
			start := int64(n-1)*tr.dur + sp.skew
			states = append(states, index.SegmentState{
				SegNo: n, StartPTS: start, EndPTS: start + tr.dur, Timescale: tr.timescale,
				Path: "/data/ch1/" + tr.repID + "/" + strconv.FormatUint(n, 10) + ".m4s",
			})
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
	return track{periodID, "0", repID, index.MediaVideo, 90000, 180000, spans}
}

func audio(periodID, repID string, spans []span) track {
	return track{periodID, "1", repID, index.MediaAudio, 48000, 96000, spans}
}

func text(periodID, repID string, spans []span) track {
	return track{periodID, "2", repID, index.MediaText, 1000, 2000, spans}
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
