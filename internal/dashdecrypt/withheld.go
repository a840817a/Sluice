package dashdecrypt

// Withheld segments: those dropped unstored for want of a key, recorded per
// segment in decrypt.json so a VOD can fetch exactly them once the keys are
// held (asState.Withheld).
//
// The record changes on ingest's path, once per withheld segment, so it is
// changed in memory and written by Flush, at most once a flushInterval
// (RunFlusher), when the channel stops, and at once when a VOD settles it.
// A crash loses at most the last interval's changes: a segment withheld then
// is not fetched into a later VOD, one a live poll stored then is offered
// again and found on disk.

import (
	"cmp"
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/a840817a/sluice/internal/cenc"
	"github.com/a840817a/sluice/internal/queue"
	"github.com/a840817a/sluice/internal/store"
)

// withheldSegment is one segment of a representation that was dropped
// unstored for want of a key: what rebuilds its request from the origin
// MPD that listed it, without planning that MPD again, and the KIDs it
// needs. The period, AdaptationSet and representation are those of the
// decrypt.json it is in.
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
	// RangeStart and RangeEnd are its byte range in the file, which only a
	// SegmentBase's index says; InitRangeStart and InitRangeEnd the init's,
	// for a SegmentBase whose MPD gives none.
	RangeStart     uint64 `json:"range_start,omitempty"`
	RangeEnd       uint64 `json:"range_end,omitempty"`
	InitRangeStart uint64 `json:"init_range_start,omitempty"`
	InitRangeEnd   uint64 `json:"init_range_end,omitempty"`
	// KIDs are the KIDs it was dropped for want of, sorted.
	KIDs []cenc.KID `json:"kids"`
}

// UnmarshalJSON reads decrypt.json. A representation's withheld entry that
// is not a list of segments, such as the list of KIDs an earlier format
// kept, is dropped with a warning: it names no segment to fetch, and the
// AdaptationSet's decision must still load.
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
			slog.Warn("withheld entry of an unknown form dropped", "rep", id, "err", err)
			continue
		}
		if st.Withheld == nil {
			st.Withheld = make(map[string][]withheldSegment)
		}
		st.Withheld[id] = segs
	}
	return nil
}

// withheldKIDs returns every KID one of segs needs, sorted.
func withheldKIDs(segs []withheldSegment) []cenc.KID {
	var out []cenc.KID
	for _, s := range segs {
		for _, k := range s.KIDs {
			if !slices.Contains(out, k) {
				out = append(out, k)
			}
		}
	}
	sortKIDs(out)
	return out
}

// cloneWithheld returns a copy of m that a writer can change, or nil for an
// empty m. The segment lists are shared: every writer replaces a list
// rather than changing it.
func cloneWithheld(m map[string][]withheldSegment) map[string][]withheldSegment {
	if len(m) == 0 {
		return nil
	}
	return maps.Clone(m)
}

// BoundWithheld keeps at most n withheld segments per representation, the
// most recent, and makes SegmentStored drop those older than what the
// channel retains. A channel whose index deletes the segments it ages out
// sets it, since a VOD of it never holds what it aged out; one that keeps
// every segment, whose VOD holds all of it, does not. n is the most a
// representation's index holds. Call it before ingest runs.
func (r *Registry) BoundWithheld(n int) {
	r.mu.Lock()
	r.withheldCap = n
	r.mu.Unlock()
}

// withhold records task's segment in its decrypted AdaptationSet's
// decrypt.json as withheld for want of the keys of kids, which count as
// used, adding them to those it was recorded with before. The record
// changes in memory; Flush writes it.
func (r *Registry) withhold(task *queue.SegmentTask, kids []cenc.KID) {
	as := asKeyOf(task)
	// plan returns as's state and the record of task's segment with kids,
	// and whether that differs from what it holds. Caller holds r.mu.
	plan := func() (asState, withheldSegment, bool) {
		st, ok := r.decrypted[as]
		if !ok {
			return st, withheldSegment{}, false
		}
		rec := withheldSegment{Number: task.SegNo, Time: task.Time, Duration: task.Duration, Timescale: task.Timescale,
			RangeStart: task.RangeStart, RangeEnd: task.RangeEnd,
			InitRangeStart: task.InitRangeStart, InitRangeEnd: task.InitRangeEnd}
		var before []cenc.KID
		if i := slices.IndexFunc(st.Withheld[task.RepID], func(s withheldSegment) bool { return s.Number == task.SegNo }); i >= 0 {
			before = st.Withheld[task.RepID][i].KIDs
		}
		rec.KIDs = slices.Clone(before)
		for _, k := range kids {
			if !slices.Contains(rec.KIDs, k) {
				rec.KIDs = append(rec.KIDs, k)
			}
		}
		sortKIDs(rec.KIDs)
		return st, rec, before == nil || !slices.Equal(before, rec.KIDs)
	}
	// The common case, a segment offered again that is already recorded
	// with every KID seen, takes one read lock.
	r.mu.RLock()
	_, _, changed := plan()
	unseen := slices.ContainsFunc(kids, func(k cenc.KID) bool { return !r.seen[k] })
	r.mu.RUnlock()
	if !changed && !unseen {
		return
	}
	// Every writer of a decrypted AdaptationSet's state holds its lock, so
	// the state read under it stays current until replaced.
	defer r.asLock(as)()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.markSeen(kids)
	r.mediaTypes[as] = task.MediaType
	st, rec, changed := plan()
	if !changed {
		return
	}
	next := st
	next.Withheld = cloneWithheld(st.Withheld)
	if next.Withheld == nil {
		next.Withheld = make(map[string][]withheldSegment)
	}
	old := st.Withheld[task.RepID]
	segs := make([]withheldSegment, 0, len(old)+1)
	for _, s := range old {
		if s.Number != rec.Number {
			segs = append(segs, s)
		}
	}
	at, _ := slices.BinarySearchFunc(segs, rec.Number, func(s withheldSegment, n uint64) int { return cmp.Compare(s.Number, n) })
	segs = slices.Insert(segs, at, rec)
	if r.withheldCap > 0 && len(segs) > r.withheldCap {
		segs = segs[len(segs)-r.withheldCap:]
	}
	next.Withheld[task.RepID] = segs
	r.decrypted[as] = next
	r.dirty[as] = true
}

// SegmentStored reports that a live ingest stored task's segment, and that
// the channel's index has let go of its representation's segments numbered
// below from (0 when it has let go of none). A withheld record of that segment ends: it is stored after all. Under
// BoundWithheld, so do the records numbered below from, which the channel
// would not have kept. A VOD's refetch does not call it: its segments
// leave the record only once republished (Refetched).
func (r *Registry) SegmentStored(task *queue.SegmentTask, from uint64) {
	as := asKeyOf(task)
	gone := func(s withheldSegment) bool {
		return s.Number == task.SegNo || (r.withheldCap > 0 && s.Number < from)
	}
	r.mu.RLock()
	any := slices.ContainsFunc(r.decrypted[as].Withheld[task.RepID], gone)
	r.mu.RUnlock()
	if !any {
		return
	}
	defer r.asLock(as)()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dropWithheld(as, task.RepID, gone)
}

// dropWithheld removes the withheld segments of representation id of as
// that gone reports. Caller holds as's lock and r.mu.
func (r *Registry) dropWithheld(as ASKey, id string, gone func(withheldSegment) bool) {
	st, ok := r.decrypted[as]
	if !ok || !slices.ContainsFunc(st.Withheld[id], gone) {
		return
	}
	var left []withheldSegment
	for _, s := range st.Withheld[id] {
		if !gone(s) {
			left = append(left, s)
		}
	}
	next := st
	next.Withheld = cloneWithheld(st.Withheld)
	if len(left) == 0 {
		delete(next.Withheld, id)
	} else {
		next.Withheld[id] = left
	}
	if len(next.Withheld) == 0 {
		next.Withheld = nil
	}
	r.decrypted[as] = next
	r.dirty[as] = true
}

// Refetchable returns, as tasks, the withheld segments whose every KID now
// has a key: what a VOD is to fetch again (Withheld). Each task names its
// period, AdaptationSet, representation, media type and segment, and
// carries what the record kept of its MPD addressing (its MPD time,
// duration, timescale and byte ranges); where to fetch it from is for the
// origin MPD to say. A segment that still lacks a key is not listed. They
// come in representation and segment order.
func (r *Registry) Refetchable() []*queue.SegmentTask {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []*queue.SegmentTask
	for as, st := range r.decrypted {
		for id, segs := range st.Withheld {
			for _, s := range segs {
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
	slices.SortFunc(out, func(a, b *queue.SegmentTask) int {
		if c := strings.Compare(a.RepKey(), b.RepKey()); c != 0 {
			return c
		}
		return cmp.Compare(a.SegNo, b.SegNo)
	})
	return out
}

// Refetched reports that the segments of done, as Refetchable named them,
// need fetching no more: stored and named by the VOD's manifests, or
// outside what the VOD holds. They leave decrypt.json, which is written at
// once, and so do their KIDs once no withheld segment of the
// representation needs them. A failure to write is logged and retried by
// the next Flush.
func (r *Registry) Refetched(done []*queue.SegmentTask) {
	byAS := make(map[ASKey]map[string][]uint64)
	for _, t := range done {
		as := asKeyOf(t)
		if byAS[as] == nil {
			byAS[as] = make(map[string][]uint64)
		}
		byAS[as][t.RepID] = append(byAS[as][t.RepID], t.SegNo)
	}
	for as, reps := range byAS {
		unlock := r.asLock(as)
		r.mu.Lock()
		for id, numbers := range reps {
			r.dropWithheld(as, id, func(s withheldSegment) bool { return slices.Contains(numbers, s.Number) })
		}
		r.mu.Unlock()
		unlock()
	}
	r.Flush()
}

// flushInterval is how often RunFlusher writes changed records.
var flushInterval = time.Second

// RunFlusher writes the withheld records that changed (Flush) every
// flushInterval until ctx ends, and once more then.
func (r *Registry) RunFlusher(ctx context.Context) {
	t := time.NewTicker(flushInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			r.Flush()
			return
		case <-t.C:
			r.Flush()
		}
	}
}

// Flush writes the decrypt.json of every AdaptationSet whose withheld
// segments changed since it was last written. One that fails to write
// stays to be written by the next Flush, and the failure is logged.
func (r *Registry) Flush() {
	r.mu.RLock()
	pending := slices.Collect(maps.Keys(r.dirty))
	r.mu.RUnlock()
	for _, as := range pending {
		r.flushAS(as)
	}
}

func (r *Registry) flushAS(as ASKey) {
	defer r.asLock(as)()
	r.mu.RLock()
	st, ok := r.decrypted[as]
	dirty := r.dirty[as]
	dir := r.asDir(as, r.mediaTypes[as])
	r.mu.RUnlock()
	if !dirty {
		return
	}
	if ok {
		if err := writeState(dir, st); err != nil {
			slog.Warn("withheld segments not recorded on disk; retried", "channel", r.channelID,
				"period", as.PeriodID, "as", as.ASID, "err", err)
			return
		}
	}
	r.mu.Lock()
	delete(r.dirty, as)
	r.mu.Unlock()
}

// asDir is the directory of AdaptationSet as, of media type mediaType.
func (r *Registry) asDir(as ASKey, mediaType string) string {
	return store.RepLocation{DataDir: r.dataDir, ChannelID: r.channelID, PeriodID: as.PeriodID,
		MediaType: mediaType, ASID: as.ASID}.ASDir()
}
