package dashingest

import (
	imdp "github.com/a840817a/sluice/internal/mpd"
	"github.com/a840817a/sluice/internal/queue"
)

// asInitRefs is the init of every representation of as that include accepts
// and whose MPD names an init, in the MPD's order. A representation whose MPD
// names no init range (a SegmentBase) takes known(repID) when it reports one:
// the range ingest probed, or the one recorded with a planned segment. When
// known has none, the range stays zero, which the fetcher reads as the whole
// file: planning and Locate agree on that for a probe that failed.
func asInitRefs(p *imdp.ParsedMPD, mpdURL string, period *imdp.ParsedPeriod, as *imdp.ParsedAdaptationSet,
	include func(*imdp.Addressing) bool, known func(repID string) (imdp.ByteRange, bool)) []queue.InitRef {
	var refs []queue.InitRef
	for _, rep := range as.Representations {
		a := p.Addressing(mpdURL, period, as, rep)
		if !include(a) {
			continue
		}
		init, ok := a.Init()
		if !ok {
			continue
		}
		if init.Range == (imdp.ByteRange{}) {
			if r, ok := known(rep.ID); ok {
				init.Range = r
			}
		}
		refs = append(refs, queue.InitRef{RepID: rep.ID, InitURL: init.URL,
			InitRangeStart: init.Range.Start, InitRangeEnd: init.Range.End})
	}
	return refs
}

// initOf is the init asInits lists for repID, zero when it lists none.
func initOf(asInits []queue.InitRef, repID string) imdp.Location {
	for _, ref := range asInits {
		if ref.RepID == repID {
			return imdp.Location{URL: ref.InitURL, Range: imdp.ByteRange{Start: ref.InitRangeStart, End: ref.InitRangeEnd}}
		}
	}
	return imdp.Location{}
}

// noKnownRange is asInitRefs's known for a path whose ranges all come from
// the MPD.
func noKnownRange(string) (imdp.ByteRange, bool) { return imdp.ByteRange{}, false }

// segmentTask is the task that fetches seg of rep, whose own init is init,
// with the inits of every representation of its AdaptationSet. Priority and
// Deadline are the caller's.
func segmentTask(channelID string, period *imdp.ParsedPeriod, as *imdp.ParsedAdaptationSet,
	rep *imdp.ParsedRepresentation, seg imdp.Segment, init imdp.Location, asInits []queue.InitRef) *queue.SegmentTask {
	return &queue.SegmentTask{
		ChannelID:      channelID,
		PeriodID:       period.ID,
		ASID:           as.ID,
		RepID:          rep.ID,
		MediaType:      string(as.MediaType),
		SegNo:          seg.Number,
		URL:            seg.Media.URL,
		FallbackURLs:   seg.Media.Fallbacks,
		RangeStart:     seg.Media.Range.Start,
		RangeEnd:       seg.Media.Range.End,
		InitURL:        init.URL,
		InitRangeStart: init.Range.Start,
		InitRangeEnd:   init.Range.End,
		Duration:       seg.Duration,
		Timescale:      seg.Timescale,
		DASHFields:     queue.DASHFields{ASInits: asInits, Time: seg.Time},
	}
}
