package dashdecrypt

// Withheld segments: those dropped unstored for want of a key, recorded per
// segment in decrypt.json so a VOD can fetch exactly them once the keys are
// held (asState.Withheld).
//
// The record changes on ingest's path, once per withheld segment, so it is
// kept in memory (Registry.records), where recording a segment costs the
// same however many are recorded, and written by Flush outside every lock
// ingest takes: from runFlusher, at most once an interval that grows with
// the file (flushDelay), when Run or the ingest that records it stops, and
// at once when a VOD settles it. A crash loses at most the last interval's changes: a segment
// withheld then is not fetched into a later VOD, one a live poll stored
// then is found on disk.

import (
	"cmp"
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/a840817a/sluice/internal/cenc"
	"github.com/a840817a/sluice/internal/queue"
	"github.com/a840817a/sluice/internal/store"
	"github.com/a840817a/sluice/internal/validate"
)

// withheldSegment is one segment of a representation that was dropped
// unstored for want of a key: what rebuilds its request from the origin
// MPD that listed it, without planning that MPD again, when it plays, and
// the KIDs it needs. The period, AdaptationSet and representation are those
// of the decrypt.json it is in.
type withheldSegment struct {
	// Number is the segment number (queue.SegmentTask.SegNo): $Number$, a
	// SegmentList's position from its startNumber, or a SegmentBase's
	// position in its index from 1.
	Number uint64 `json:"number"`
	// Time is the MPD time $Time$ addressing names it by, and Duration its
	// duration, both in Timescale: the MPD's, or for a SegmentBase its
	// index's.
	Time      uint64 `json:"time,omitempty"`
	Duration  uint64 `json:"duration,omitempty"`
	Timescale uint32 `json:"timescale,omitempty"`
	// Start is the segment's decode time (its tfdt) in StartTimescale, its
	// track's: the clock the index times stored segments by. StartTimescale
	// is 0 when it could not be read.
	Start          uint64 `json:"start,omitempty"`
	StartTimescale uint32 `json:"start_timescale,omitempty"`
	// RangeStart and RangeEnd are its byte range in the file, which only a
	// SegmentBase's index says; InitRangeStart and InitRangeEnd the init's,
	// for a SegmentBase whose MPD gives none.
	RangeStart     uint64 `json:"range_start,omitempty"`
	RangeEnd       uint64 `json:"range_end,omitempty"`
	InitRangeStart uint64 `json:"init_range_start,omitempty"`
	InitRangeEnd   uint64 `json:"init_range_end,omitempty"`
	// KIDs are the KIDs it was dropped for want of, sorted.
	KIDs []cenc.KID `json:"kids"`

	// gone marks an entry removed from the record (repRecord).
	gone bool
}

// span is when s plays, in seconds of its track's clock, and false when its
// start could not be read.
func (s withheldSegment) span() (start, end float64, ok bool) {
	if s.StartTimescale == 0 {
		return 0, 0, false
	}
	start = float64(s.Start) / float64(s.StartTimescale)
	end = start
	if s.Timescale > 0 {
		end += float64(s.Duration) / float64(s.Timescale)
	}
	return start, end, true
}

// UnmarshalJSON reads decrypt.json. A representation's withheld entry that
// cannot be read is dropped with a warning: the AdaptationSet's decision
// must still load, or its next segments would be stored as ciphertext
// beside the clear ones.
func (st *asState) UnmarshalJSON(data []byte) error {
	type plain asState
	var aux struct {
		plain
		Withheld map[string]json.RawMessage `json:"withheld,omitempty"`
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*st = asState(aux.plain)
	st.Withheld = nil
	for id, raw := range aux.Withheld {
		var segs []withheldSegment
		if err := json.Unmarshal(raw, &segs); err != nil {
			slog.Warn("unreadable withheld entry dropped", "rep", id, "err", err)
			continue
		}
		if st.Withheld == nil {
			st.Withheld = make(map[string][]withheldSegment)
		}
		st.Withheld[id] = segs
	}
	return nil
}

// repRecord is what one representation has withheld. segs only grows by
// appending, in the order segments were withheld, and an entry removed is
// marked gone, so a snapshot (Registry.snapshot) can keep a prefix of it
// while ingest records more; an entry is changed in place only once no
// snapshot shares segs, which is copied first otherwise. kids counts the
// entries that need each KID, so what the representation lacks is known
// without walking them.
type repRecord struct {
	segs []withheldSegment
	// at maps a segment number to its entry in segs.
	at   map[uint64]int
	kids map[cenc.KID]int
	// shared is set while a snapshot may hold segs.
	shared bool
	// over is the episode of dropping the oldest entries because the record
	// is over its safety cap (Registry.bound), which lasts until the record
	// is under the cap again (endEpisode). It is not written to disk.
	over capEpisode
}

// capEpisode is what a record dropped, since it first went over its safety
// cap, while it stayed there: how many, and the lowest and highest numbers.
// The zero value is no episode.
type capEpisode struct {
	dropped     int
	first, last uint64
}

// add counts the segments numbered numbers, which are not empty, as dropped.
func (e *capEpisode) add(numbers []uint64) {
	lo, hi := slices.Min(numbers), slices.Max(numbers)
	if e.dropped == 0 {
		e.first, e.last = lo, hi
	} else {
		e.first, e.last = min(e.first, lo), max(e.last, hi)
	}
	e.dropped += len(numbers)
}

func newRepRecord() *repRecord {
	return &repRecord{at: make(map[uint64]int), kids: make(map[cenc.KID]int)}
}

func (rec *repRecord) live() int { return len(rec.at) }

func (rec *repRecord) empty() bool { return len(rec.at) == 0 }

// own makes segs safe to change in place.
func (rec *repRecord) own() {
	if rec.shared {
		rec.segs = slices.Clone(rec.segs)
		rec.shared = false
	}
}

// put records s, merging its KIDs into those an entry of its number has,
// and reports whether that changed the record.
func (rec *repRecord) put(s withheldSegment) bool {
	i, ok := rec.at[s.Number]
	if !ok {
		sortKIDs(s.KIDs)
		for _, k := range s.KIDs {
			rec.kids[k]++
		}
		rec.at[s.Number] = len(rec.segs)
		rec.segs = append(rec.segs, s)
		return true
	}
	var add []cenc.KID
	for _, k := range s.KIDs {
		if !slices.Contains(rec.segs[i].KIDs, k) && !slices.Contains(add, k) {
			add = append(add, k)
		}
	}
	if len(add) == 0 {
		return false
	}
	rec.own()
	kids := append(slices.Clone(rec.segs[i].KIDs), add...)
	sortKIDs(kids)
	rec.segs[i].KIDs = kids
	for _, k := range add {
		rec.kids[k]++
	}
	return true
}

// has reports whether an entry records segment n with every KID of kids.
func (rec *repRecord) has(n uint64, kids []cenc.KID) bool {
	i, ok := rec.at[n]
	return ok && !slices.ContainsFunc(kids, func(k cenc.KID) bool { return !slices.Contains(rec.segs[i].KIDs, k) })
}

// drop removes the entries gone reports, and reports whether it removed
// any. segs is compacted once most of it is removed.
func (rec *repRecord) drop(gone func(withheldSegment) bool) bool {
	removed := 0
	for n, i := range rec.at {
		if !gone(rec.segs[i]) {
			continue
		}
		if removed == 0 {
			rec.own()
		}
		removed++
		rec.segs[i].gone = true
		for _, k := range rec.segs[i].KIDs {
			if rec.kids[k]--; rec.kids[k] == 0 {
				delete(rec.kids, k)
			}
		}
		delete(rec.at, n)
	}
	if removed > 0 && len(rec.segs) > 2*len(rec.at)+16 {
		kept := make([]withheldSegment, 0, len(rec.at))
		for _, s := range rec.segs {
			if !s.gone {
				rec.at[s.Number] = len(kept)
				kept = append(kept, s)
			}
		}
		rec.segs = kept
	}
	return removed > 0
}

// entries returns the recorded segments of segs, in number order.
func entries(segs []withheldSegment) []withheldSegment {
	out := make([]withheldSegment, 0, len(segs))
	for _, s := range segs {
		if !s.gone {
			out = append(out, s)
		}
	}
	slices.SortFunc(out, func(a, b withheldSegment) int { return cmp.Compare(a.Number, b.Number) })
	return out
}

// kidList returns every KID an entry needs, sorted.
func (rec *repRecord) kidList() []cenc.KID {
	out := slices.Collect(maps.Keys(rec.kids))
	sortKIDs(out)
	return out
}

// needsAny reports whether an entry needs a KID of kids.
func (rec *repRecord) needsAny(kids []cenc.KID) bool {
	for _, k := range kids {
		if rec.kids[k] > 0 {
			return true
		}
	}
	return false
}

// recordOf returns the record of representation id of as, made if make is
// set; nil otherwise when there is none. Caller holds r.mu, for writing
// when make is set.
func (r *Registry) recordOf(as ASKey, id string, make bool) *repRecord {
	reps := r.records[as]
	if reps == nil {
		if !make {
			return nil
		}
		reps = map[string]*repRecord{}
		r.records[as] = reps
	}
	rec := reps[id]
	if rec == nil && make {
		rec = newRepRecord()
		reps[id] = rec
	}
	return rec
}

// endEpisode ends the cap episode of representation id of as, if its record
// is in one and has fallen under the cap, with one line saying how much it
// dropped. A record is only discarded empty (forget), after it has ended its
// episode here, so the only one that never ends is the process's. Call it
// after entries leave a record and before forget. Caller holds r.mu for
// writing.
func (r *Registry) endEpisode(as ASKey, id string, rec *repRecord) {
	if rec.over.dropped == 0 || rec.live() >= r.bound {
		return
	}
	slog.Info("withheld record back under its safety cap",
		"channel", r.channelID, "period", as.PeriodID, "as", as.ASID, "rep", id,
		"dropped", rec.over.dropped, "first", rec.over.first, "last", rec.over.last, "cap", r.bound)
	rec.over = capEpisode{}
}

// forget removes the record of representation id of as if it is empty.
// Caller holds r.mu for writing.
func (r *Registry) forget(as ASKey, id string) {
	if rec := r.records[as][id]; rec != nil && rec.empty() {
		delete(r.records[as], id)
		// Nothing withheld needs the timescale now. A refused representation
		// keeps its entry: addRep read it from an init that is not stored.
		if !slices.Contains(r.decrypted[as].Refused, id) {
			delete(r.trackTS, repKey{as, id})
		}
		if len(r.records[as]) == 0 {
			delete(r.records, as)
		}
	}
}

// touch notes a change to as's state or records for the next write. Caller
// holds r.mu for writing.
func (r *Registry) touch(as ASKey) {
	r.seq[as]++
	r.dirty[as] = true
}

// loadWithheld puts the withheld segments of st, as read from as's
// decrypt.json, in the records. Caller holds r.mu for writing.
func (r *Registry) loadWithheld(as ASKey, st asState) {
	for id, segs := range st.Withheld {
		rec := r.recordOf(as, id, true)
		for _, s := range segs {
			r.markSeen(s.KIDs)
			rec.put(s)
		}
		r.forget(as, id)
	}
}

// timing returns when task's segment, fetched as data, starts in its
// track's clock: its tfdt and the timescale of its track's init, from the
// stored init, or the refused one addRep read. The timescale is 0 when
// either cannot be read.
func (r *Registry) timing(task *queue.SegmentTask, data []byte) (uint64, uint32) {
	info, err := validate.ValidateSegment(data)
	if err != nil {
		return 0, 0
	}
	key := repKey{asKeyOf(task), task.RepID}
	r.mu.RLock()
	ts, ok := r.trackTS[key]
	r.mu.RUnlock()
	if !ok {
		var err error
		if ts, err = validate.ReadInitTimescale(location(r.dataDir, r.channelID, task).InitPath()); err != nil {
			return 0, 0
		}
		r.mu.Lock()
		r.trackTS[key] = ts
		r.mu.Unlock()
	}
	return info.BaseMediaDecodeTime, ts
}

// withhold records task's segment, fetched as data, in its decrypted
// AdaptationSet's record as withheld for want of the keys of kids, which
// count as used, adding them to those it was recorded with before. The
// record changes in memory; Flush writes it.
func (r *Registry) withhold(task *queue.SegmentTask, data []byte, kids []cenc.KID) {
	as := asKeyOf(task)
	// The common case, a segment offered again that is already recorded
	// with every KID seen, takes one read lock.
	r.mu.RLock()
	_, decrypted := r.decrypted[as]
	rec := r.recordOf(as, task.RepID, false)
	known := rec != nil && rec.has(task.SegNo, kids)
	unseen := slices.ContainsFunc(kids, func(k cenc.KID) bool { return !r.seen[k] })
	r.mu.RUnlock()
	if !decrypted || (known && !unseen) {
		return
	}
	s := withheldSegment{Number: task.SegNo, Time: task.Time, Duration: task.Duration, Timescale: task.Timescale,
		RangeStart: task.RangeStart, RangeEnd: task.RangeEnd,
		InitRangeStart: task.InitRangeStart, InitRangeEnd: task.InitRangeEnd,
		KIDs: slices.Clone(kids)}
	if !known {
		s.Start, s.StartTimescale = r.timing(task, data)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.markSeen(kids)
	if _, ok := r.decrypted[as]; !ok {
		return
	}
	r.mediaTypes[as] = task.MediaType
	rec = r.recordOf(as, task.RepID, true)
	if !rec.put(s) {
		return
	}
	if r.bound > 0 && rec.live() > r.bound {
		// Keep the most recently withheld: drop the lowest numbers.
		numbers := slices.Sorted(maps.Keys(rec.at))
		over := numbers[:len(numbers)-r.bound]
		rec.drop(func(w withheldSegment) bool { _, found := slices.BinarySearch(over, w.Number); return found })
		// A stalled live edge drops one segment per segment withheld, for as
		// long as the key is missing: only the first drop of an episode
		// warns, and endEpisode reports the rest.
		first := rec.over.dropped == 0
		rec.over.add(over)
		if first {
			slog.Warn("withheld record over its safety cap: oldest withheld segments dropped, and will be while it stays over; the VOD will lack them",
				"channel", r.channelID, "period", as.PeriodID, "as", as.ASID, "rep", task.RepID,
				"dropped", len(over), "first", over[0], "last", over[len(over)-1], "cap", r.bound)
		}
	}
	r.touch(as)
}

// SegmentStored reports that a live ingest stored task's segment. A
// withheld record of it ends: it is stored after all. Under a bound (Open)
// or TrimByRetainedSince, the records of task's period and of every other
// period with records are also trimmed by retainedSince, which says, for a
// period, the media time in seconds before which the index has let its
// segments go, +Inf once it has let the whole period go, and false when it
// cannot tell. It is not called unless there are records to trim. A VOD's
// refetch does not call SegmentStored: its segments leave the record only
// once republished (refetched).
func (r *Registry) SegmentStored(task *queue.SegmentTask, retainedSince func(periodID string) (float64, bool)) {
	as := asKeyOf(task)
	r.mu.RLock()
	if len(r.records) == 0 {
		r.mu.RUnlock()
		return
	}
	var stored bool
	if rec := r.recordOf(as, task.RepID, false); rec != nil {
		_, stored = rec.at[task.SegNo]
	}
	periods := r.periodsToTrimLocked()
	r.mu.RUnlock()

	cutoffs := cutoffsOf(periods, retainedSince)
	if !stored && len(cutoffs) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if stored {
		if rec := r.recordOf(as, task.RepID, false); rec != nil &&
			rec.drop(func(s withheldSegment) bool { return s.Number == task.SegNo }) {
			r.touch(as)
			r.endEpisode(as, task.RepID, rec)
			r.forget(as, task.RepID)
		}
	}
	r.trimToLocked(cutoffs)
}

// Trimmed reports that history was just trimmed: the withheld records of
// every period that play before what retainedSince says the index now keeps
// end now, rather than at the next segment stored. It does nothing unless
// the registry trims by retention (Open, TrimByRetainedSince), and, as
// SegmentStored does, asks retainedSince only when there are records.
func (r *Registry) Trimmed(retainedSince func(periodID string) (float64, bool)) {
	r.mu.RLock()
	periods := r.periodsToTrimLocked()
	r.mu.RUnlock()
	cutoffs := cutoffsOf(periods, retainedSince)
	if len(cutoffs) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.trimToLocked(cutoffs)
}

// periodsToTrimLocked lists the periods with records, when the registry
// trims them by retention at all. Caller holds r.mu.
func (r *Registry) periodsToTrimLocked() []string {
	if r.bound == 0 && !r.trims {
		return nil
	}
	var periods []string
	for a := range r.records {
		if !slices.Contains(periods, a.PeriodID) {
			periods = append(periods, a.PeriodID)
		}
	}
	return periods
}

// cutoffsOf asks retainedSince for the cutoff of each period it can tell.
func cutoffsOf(periods []string, retainedSince func(periodID string) (float64, bool)) map[string]float64 {
	cutoffs := make(map[string]float64, len(periods))
	for _, p := range periods {
		if sec, ok := retainedSince(p); ok {
			cutoffs[p] = sec
		}
	}
	return cutoffs
}

// trimToLocked trims each period's records to its cutoff, once per cutoff.
// A period the index trimmed nothing from has cutoff 0, and no record plays
// before that. Caller holds r.mu for writing.
func (r *Registry) trimToLocked(cutoffs map[string]float64) {
	for p, cutoff := range cutoffs {
		if last, ok := r.trimmedAt[p]; ok && last == cutoff {
			continue
		}
		r.trimmedAt[p] = cutoff
		r.trimLocked(p, cutoff)
	}
}

// trimLocked drops the records of period p that play before cutoff, or
// all of them for an infinite cutoff. A record whose timing could not be
// read is dropped only then. Caller holds r.mu for writing.
func (r *Registry) trimLocked(p string, cutoff float64) {
	gone := func(s withheldSegment) bool {
		if math.IsInf(cutoff, 1) {
			return true
		}
		_, end, ok := s.span()
		return ok && end < cutoff
	}
	for as, reps := range r.records {
		if as.PeriodID != p {
			continue
		}
		for id, rec := range reps {
			if rec.drop(gone) {
				r.touch(as)
				r.endEpisode(as, id, rec)
				r.forget(as, id)
			}
		}
	}
}

// refetchable returns, as tasks, the withheld segments whose every KID now
// has a key: what a VOD is to fetch again (planRefetch). Each task names
// its period, AdaptationSet, representation, media type and segment, and
// carries what the record kept of its MPD addressing (its MPD time,
// duration, timescale and byte ranges); where to fetch it from is for the
// origin MPD to say. A segment that still lacks a key is not listed. They
// come in representation and segment order. Caller holds r.mu.
func (r *Registry) refetchable() []*queue.SegmentTask {
	var out []*queue.SegmentTask
	for as, reps := range r.records {
		for id, rec := range reps {
			for _, i := range rec.at {
				s := rec.segs[i]
				if slices.ContainsFunc(s.KIDs, func(k cenc.KID) bool { _, held := r.keys[k]; return !held }) {
					continue
				}
				out = append(out, &queue.SegmentTask{
					ChannelID: r.channelID, PeriodID: as.PeriodID, ASID: as.ASID, RepID: id,
					MediaType: r.mediaTypes[as], SegNo: s.Number, Duration: s.Duration, Timescale: s.Timescale,
					RangeStart: s.RangeStart, RangeEnd: s.RangeEnd,
					InitRangeStart: s.InitRangeStart, InitRangeEnd: s.InitRangeEnd,
					DASHFields: queue.DASHFields{Time: s.Time},
				})
			}
		}
	}
	slices.SortFunc(out, byRepThenSegment)
	return out
}

// byRepThenSegment orders tasks by representation, then segment.
func byRepThenSegment(a, b *queue.SegmentTask) int {
	if c := strings.Compare(a.RepKey(), b.RepKey()); c != 0 {
		return c
	}
	return cmp.Compare(a.SegNo, b.SegNo)
}

// planRefetch returns the withheld segments a VOD is to fetch now: the
// withheld segments whose every KID now has a key, in representation and
// segment order, less what the registry's own
// retention says the VOD cannot hold. vodStarts maps a period to the
// earliest start, in seconds of the track clock the index times stored
// segments by, of any segment the VOD publishes in it, of any
// AdaptationSet; a period the VOD publishes nothing of is absent.
//
// An unbounded registry (Open) returns all of them, and
// ignores vodStarts: its VOD holds everything the channel stored. A
// bounded one, whose index deleted what it aged out, holds nothing of a
// period before the oldest segment the VOD publishes, so of a period, the
// VOD holds what adjoins that segment by media time, directly or through
// other withheld segments of the period: one withheld before the first
// stored, up to the end, or in a gap. A segment that ends before that run
// starts is a block the channel had already let go of, which would come
// back alone before a gap, and is dropped from the record as refetched
// drops it, which is written at once. A segment whose time was not
// recorded is kept, and so is one whose duration was not (it ends where it
// starts): its end is unknown, so it cannot be judged to adjoin, and
// dropping it would lose a segment that does. A period the VOD publishes
// nothing of cannot be judged, so its segments are not returned, since
// they would come back as a period of withheld segments alone, but stay
// recorded: only the index letting the period go ends them
// (SegmentStored).
func (r *Registry) planRefetch(vodStarts map[string]float64) []*queue.SegmentTask {
	r.mu.Lock()
	withheld := r.refetchable()
	if r.bound == 0 {
		r.mu.Unlock()
		return withheld
	}
	span := func(t *queue.SegmentTask) (start, end float64, ok bool) {
		rec := r.recordOf(asKeyOf(t), t.RepID, false)
		if rec == nil {
			return 0, 0, false
		}
		i, found := rec.at[t.SegNo]
		if !found {
			return 0, 0, false
		}
		return rec.segs[i].span()
	}
	inside, outside, skipped := beforeVOD(withheld, vodStarts, span)
	r.dropLocked(outside)
	r.mu.Unlock()

	if len(skipped) > 0 {
		slog.Info("withheld segments of periods the VOD holds nothing of left recorded, not fetched", "channel", r.channelID, "segments", len(skipped))
	}
	if len(outside) > 0 {
		slog.Info("withheld segments older than the VOD dropped", "channel", r.channelID, "segments", len(outside))
		r.Flush()
	}
	return inside
}

// beforeVOD splits withheld into the segments a VOD can hold, those it
// cannot, and those of a period it publishes nothing of (planRefetch), by
// media time as span reports it, given the earliest start the VOD
// publishes of each period.
func beforeVOD(withheld []*queue.SegmentTask, first map[string]float64, span func(*queue.SegmentTask) (start, end float64, ok bool)) (inside, outside, skipped []*queue.SegmentTask) {
	// A segment adjoins the next if it ends this close before it starts:
	// track clocks and segment durations do not line up to the sample.
	const slack = 0.5
	type timed struct {
		t          *queue.SegmentTask
		start, end float64
	}
	byPeriod := make(map[string][]timed)
	for _, t := range withheld {
		start, end, ok := span(t)
		if !ok || end <= start {
			inside = append(inside, t)
			continue
		}
		byPeriod[t.PeriodID] = append(byPeriod[t.PeriodID], timed{t, start, end})
	}
	for p, ts := range byPeriod {
		frontier, held := first[p]
		if !held {
			for _, x := range ts {
				skipped = append(skipped, x.t)
			}
			continue
		}
		// Latest first, so each kept segment can carry the run back.
		slices.SortFunc(ts, func(a, b timed) int { return cmp.Compare(b.start, a.start) })
		for _, x := range ts {
			if x.end+slack >= frontier {
				inside = append(inside, x.t)
				frontier = min(frontier, x.start)
			} else {
				outside = append(outside, x.t)
			}
		}
	}
	slices.SortFunc(inside, byRepThenSegment)
	slices.SortFunc(outside, byRepThenSegment)
	slices.SortFunc(skipped, byRepThenSegment)
	return inside, outside, skipped
}

// refetched reports that the segments of done, as planRefetch named them,
// are stored and named by the VOD's manifests, so need fetching no more.
// They leave decrypt.json, which is written at once, and so do their KIDs
// once no withheld segment of the representation needs them. A failure
// to write is logged and retried by the next Flush.
func (r *Registry) refetched(done []*queue.SegmentTask) {
	r.mu.Lock()
	r.dropLocked(done)
	r.mu.Unlock()
	r.Flush()
}

// dropLocked removes the records of the segments of done. Caller holds
// r.mu for writing.
func (r *Registry) dropLocked(done []*queue.SegmentTask) {
	type rk struct {
		as ASKey
		id string
	}
	byRep := make(map[rk][]uint64)
	for _, t := range done {
		k := rk{asKeyOf(t), t.RepID}
		byRep[k] = append(byRep[k], t.SegNo)
	}
	for k, numbers := range byRep {
		if rec := r.recordOf(k.as, k.id, false); rec != nil &&
			rec.drop(func(s withheldSegment) bool { return slices.Contains(numbers, s.Number) }) {
			r.touch(k.as)
			r.endEpisode(k.as, k.id, rec)
			r.forget(k.as, k.id)
		}
	}
}

// snapshot is what writeAS writes of one AdaptationSet.
type snapshot struct {
	st   asState
	segs map[string][]withheldSegment
}

// snapshotLocked takes as's state and records as they are now, sharing
// the records' entries rather than copying them. Caller holds r.mu for
// writing.
func (r *Registry) snapshotLocked(as ASKey) snapshot {
	snap := snapshot{st: r.decrypted[as]}
	for id, rec := range r.records[as] {
		if len(rec.segs) > 0 {
			if snap.segs == nil {
				snap.segs = make(map[string][]withheldSegment)
			}
			snap.segs[id] = rec.segs[:len(rec.segs):len(rec.segs)]
			rec.shared = true
		}
	}
	return snap
}

// state is the decrypt.json snap writes.
func (snap snapshot) state() asState {
	st := snap.st
	st.Withheld = nil
	for id, segs := range snap.segs {
		if e := entries(segs); len(e) > 0 {
			if st.Withheld == nil {
				st.Withheld = make(map[string][]withheldSegment)
			}
			st.Withheld[id] = e
		}
	}
	return st
}

// fileLock returns the lock that orders as's decrypt.json writes.
func (r *Registry) fileLock(as ASKey) *sync.Mutex {
	r.locksMu.Lock()
	defer r.locksMu.Unlock()
	l := r.fileLocks[as]
	if l == nil {
		l = new(sync.Mutex)
		r.fileLocks[as] = l
	}
	return l
}

// writeAS writes as's decrypt.json from its state and records as they are
// now, unless a write of them or of a later change already happened. It
// encodes and writes outside r.mu, so ingest recording a segment never
// waits for the disk; the file lock keeps an older snapshot from
// overwriting a newer one. It returns the bytes written.
func (r *Registry) writeAS(as ASKey) (int, error) {
	l := r.fileLock(as)
	l.Lock()
	defer l.Unlock()
	r.mu.Lock()
	_, ok := r.decrypted[as]
	v := r.seq[as]
	if !ok || r.written[as] >= v {
		if r.written[as] >= v {
			delete(r.dirty, as)
		}
		r.mu.Unlock()
		return 0, nil
	}
	snap := r.snapshotLocked(as)
	dir := r.asDir(as, r.mediaTypes[as])
	r.mu.Unlock()

	n, err := writeStateSize(dir, snap.state())
	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil {
		return 0, err
	}
	r.written[as] = v
	if r.seq[as] == v {
		delete(r.dirty, as)
	}
	return n, nil
}

// flushDelay is how long runFlusher waits after a Flush that wrote at most
// size bytes to one file: flushInterval, plus as much again for each
// flushBytesPerInterval it wrote, up to maxFlushDelay. A record grown large
// is rewritten less often, at the cost of more of it lost to a crash.
func flushDelay(size int64) time.Duration {
	d := flushInterval + time.Duration(size/flushBytesPerInterval)*flushInterval
	return min(d, maxFlushDelay)
}

var (
	// flushInterval is the shortest time between two Flushes of
	// runFlusher.
	flushInterval = time.Second
	// maxFlushDelay is the longest.
	maxFlushDelay = 30 * time.Second
)

const flushBytesPerInterval = 512 << 10

// runFlusher writes what changed (Flush) until ctx ends, and once more
// then, waiting flushDelay between two Flushes.
func (r *Registry) runFlusher(ctx context.Context) {
	t := time.NewTimer(flushInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			r.Flush()
			return
		case <-t.C:
			r.Flush()
			t.Reset(flushDelay(r.flushedBytes.Load()))
		}
	}
}

// Flush writes the decrypt.json of every AdaptationSet whose state or
// records changed since it was last written. One that fails to write stays
// to be written by the next Flush; the failure is logged once until a
// write succeeds again.
func (r *Registry) Flush() {
	r.mu.RLock()
	pending := slices.Collect(maps.Keys(r.dirty))
	r.mu.RUnlock()
	var largest int64
	for _, as := range pending {
		n, err := r.writeAS(as)
		r.mu.Lock()
		first := err != nil && !r.failing[as]
		recovered := err == nil && r.failing[as]
		if err != nil {
			r.failing[as] = true
		} else {
			delete(r.failing, as)
		}
		r.mu.Unlock()
		switch {
		case first:
			slog.Warn("withheld segments not recorded on disk; retried until written", "channel", r.channelID,
				"period", as.PeriodID, "as", as.ASID, "err", err)
		case recovered:
			slog.Info("withheld segments recorded on disk again", "channel", r.channelID,
				"period", as.PeriodID, "as", as.ASID)
		}
		largest = max(largest, int64(n))
	}
	if len(pending) > 0 {
		r.flushedBytes.Store(largest)
	}
}

// asDir is the directory of AdaptationSet as, of media type mediaType.
func (r *Registry) asDir(as ASKey, mediaType string) string {
	return store.RepLocation{DataDir: r.dataDir, ChannelID: r.channelID, PeriodID: as.PeriodID,
		MediaType: mediaType, ASID: as.ASID}.ASDir()
}
