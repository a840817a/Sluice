package dashingest

import (
	imdp "github.com/a840817a/sluice/internal/mpd"
	"github.com/a840817a/sluice/internal/queue"
)

// Locate completes tasks, each naming one segment the channel already
// planned once (its period, AdaptationSet, representation, segment number
// and, where its addressing needs them, its MPD time and byte range), into
// tasks that fetch it, from the origin MPD that described its period: Live
// for a period it lists, else, or when Live's addressing no longer names
// the segment, the copy saved for the period (VOD). Nothing
// is planned and the clock is not read, so it locates a segment a dynamic
// MPD has since left behind as well as one it still lists. mpdURL is the
// URL the MPD was fetched from.
//
// The returned tasks have no deadline: they are finite work. They come in
// the order given, prioritised so. A task whose period, AdaptationSet or
// representation no description lists, or whose addressing cannot locate
// it (SegmentLocation), is returned in unlocated, unchanged. tasks are not
// modified.
func (d *Description) Locate(mpdURL string, tasks []*queue.SegmentTask) (located, unlocated []*queue.SegmentTask) {
	final := d.Live()
	if final == nil {
		return nil, tasks
	}
	periods := make(map[string]*imdp.ParsedPeriod, len(final.Periods))
	for _, p := range final.Periods {
		periods[p.ID] = p
	}
	saved := make(map[string]*imdp.ParsedPeriod)
	savedCopy := func(id string) *imdp.ParsedPeriod {
		p, ok := saved[id]
		if !ok {
			p, _ = d.unlistedPeriod(final, id)
			saved[id] = p
		}
		return p
	}
	// The init range ingest probed for a SegmentBase whose MPD names none is
	// recorded with each of its segments; any task of the batch tells it for
	// its representation, siblings' included. A representation no task of
	// the batch records one for keeps a zero range, as when planning its
	// probe failed.
	recorded := make(map[string]imdp.ByteRange)
	for _, t := range tasks {
		if t.InitRangeEnd > 0 {
			recorded[t.RepKey()] = imdp.ByteRange{Start: t.InitRangeStart, End: t.InitRangeEnd}
		}
	}
	for _, t := range tasks {
		period, listed := periods[t.PeriodID]
		if !listed {
			period = savedCopy(t.PeriodID)
		}
		out, ok := locateTask(final, mpdURL, period, t, recorded)
		if !ok && listed {
			// A dynamic MPD's SegmentList may have slid past the segment
			// since: the copy saved for the period may still list it.
			out, ok = locateTask(final, mpdURL, savedCopy(t.PeriodID), t, recorded)
		}
		if !ok {
			unlocated = append(unlocated, t)
			continue
		}
		out.Priority = len(located)
		located = append(located, out)
	}
	return located, unlocated
}

// locateTask returns a copy of t located in period of p, or false. recorded
// holds the probed init ranges of the batch by queue.RepKey.
func locateTask(p *imdp.ParsedMPD, mpdURL string, period *imdp.ParsedPeriod, t *queue.SegmentTask, recorded map[string]imdp.ByteRange) (*queue.SegmentTask, bool) {
	if period == nil {
		return nil, false
	}
	var as *imdp.ParsedAdaptationSet
	for _, a := range period.AdaptationSets {
		if a.ID == t.ASID {
			as = a
			break
		}
	}
	if as == nil {
		return nil, false
	}
	var rep *imdp.ParsedRepresentation
	for _, r := range as.Representations {
		if r.ID == t.RepID {
			rep = r
			break
		}
	}
	inits := asInitRefs(p, mpdURL, period, as, func(*imdp.Addressing) bool { return true },
		func(repID string) (imdp.ByteRange, bool) {
			r, ok := recorded[repKey(t.ChannelID, t.PeriodID, t.ASID, repID)]
			return r, ok
		})
	if rep == nil {
		return nil, false
	}
	a := p.Addressing(mpdURL, period, as, rep)
	media, ok := a.SegmentLocation(t.SegNo, t.Time, imdp.ByteRange{Start: t.RangeStart, End: t.RangeEnd})
	if !ok {
		return nil, false
	}
	out := &queue.SegmentTask{
		ChannelID:    t.ChannelID,
		PeriodID:     t.PeriodID,
		ASID:         t.ASID,
		RepID:        t.RepID,
		MediaType:    t.MediaType,
		SegNo:        t.SegNo,
		URL:          media.URL,
		FallbackURLs: media.Fallbacks,
		RangeStart:   media.Range.Start,
		RangeEnd:     media.Range.End,
		Duration:     t.Duration,
		Timescale:    t.Timescale,
		DASHFields:   queue.DASHFields{ASInits: inits, Time: t.Time},
	}
	if out.MediaType == "" {
		out.MediaType = string(as.MediaType)
	}
	// Duration is in the timescale the segment was planned with, which for
	// a SegmentBase is its index's rather than the MPD's; the record keeps
	// both. One recorded without them takes the MPD's.
	if out.Timescale == 0 {
		out.Timescale = uint32(a.Timing().Timescale)
	}
	if out.Duration == 0 {
		out.Duration = a.Timing().Duration
	}
	for _, init := range inits {
		if init.RepID == rep.ID {
			out.InitURL, out.InitRangeStart, out.InitRangeEnd = init.InitURL, init.InitRangeStart, init.InitRangeEnd
		}
	}
	return out, true
}
