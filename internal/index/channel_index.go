// Package index maintains the in-memory segment state for each channel.
package index

import (
	"cmp"
	"slices"
	"sync"
	"time"
)

// SegmentStatus is the lifecycle state of one segment.
type SegmentStatus int8

const (
	StatusDiscovered SegmentStatus = iota
	StatusFetching
	StatusCommitted // written to disk, awaiting A/V barrier
	StatusPublished // included in live MPD window
	StatusExpired   // slid out of window but file may still be on disk
)

func (s SegmentStatus) String() string {
	switch s {
	case StatusDiscovered:
		return "DISCOVERED"
	case StatusFetching:
		return "FETCHING"
	case StatusCommitted:
		return "COMMITTED"
	case StatusPublished:
		return "PUBLISHED"
	case StatusExpired:
		return "EXPIRED"
	default:
		return "UNKNOWN"
	}
}

// SegmentState is metadata for one downloaded segment held in the ring buffer.
type SegmentState struct {
	SegNo     uint64
	StartPTS  int64 // baseMediaDecodeTime from tfdt (timescale units)
	EndPTS    int64 // StartPTS + duration (timescale units)
	Timescale uint32
	Path      string // committed file path
	InitPath  string // empty for self-contained segments (MPEG-TS)
	Status    SegmentStatus
	CommitAt  time.Time
	Retries   int
	// Discontinuity marks a timeline break immediately before this segment,
	// carried through from the source (HLS EXT-X-DISCONTINUITY) so the outbound
	// playlist can re-emit it.
	Discontinuity bool

	// KeyURI and IV describe the AES-128 key this segment is still encrypted
	// with, for segments stored as ciphertext (passthrough mode). Both are empty
	// for cleartext segments, including ones decrypted during ingest.
	KeyURI string
	IV     []byte
}

// StartSec and EndSec convert PTS to seconds using the segment's timescale.
func (s *SegmentState) StartSec() float64 {
	if s.Timescale == 0 {
		return 0
	}
	return float64(s.StartPTS) / float64(s.Timescale)
}
func (s *SegmentState) EndSec() float64 {
	if s.Timescale == 0 {
		return 0
	}
	return float64(s.EndPTS) / float64(s.Timescale)
}

// ChannelIndex is the top-level index for one channel.
// It is safe for concurrent use.
type ChannelIndex struct {
	mu      sync.RWMutex
	periods map[string]*PeriodState
	// policy decides when a committed segment is published; see Commit.
	policy PublishPolicy
	// retention is what the index keeps; see Retention.
	retention Retention
	// ringCap is each representation's ring capacity: 0 (unbounded) unless
	// retention is bounded. A period takes it when it is created, so tests in
	// this package that set it directly do so before the first Period call.
	ringCap int

	// retainMu serialises the retention rules (see retain) and guards
	// advanced and every period's edgeSec, markSec and drained. It is taken
	// before any other lock of the index.
	retainMu sync.Mutex
	// advanced is how much media time the channel has moved forward: the sum
	// of every advance of any period's live edge. A period idle for a window
	// of it has fallen out of the window.
	advanced float64
	// surplus is what a rebuild found beyond what the index holds and the
	// retention lets go: files to hand to the next Commit's Removed. Guarded
	// by retainMu.
	surplus []surplusFile
}

// surplusFile is a segment file the rebuild let go of, with the
// representation it belongs to, so the next Commit can tell that the ring
// holds it again.
type surplusFile struct {
	rep  *RepresentationState
	path string
}

// NewChannelIndex returns an empty index that publishes under policy and
// keeps what retention says. The policy follows the channel's source
// protocol, and every index built for a channel — live, rebuilt at a restart,
// rebuilt for VOD — must use the same one, or segments a player has already
// seen can vanish when the index is rebuilt.
func NewChannelIndex(policy PublishPolicy, retention Retention) *ChannelIndex {
	ci := &ChannelIndex{periods: make(map[string]*PeriodState), policy: policy, retention: retention}
	if retention.Bounded {
		ci.ringCap = liveRingCapacity
	}
	return ci
}

// CommitResult is what one Commit did.
type CommitResult struct {
	// New is false when the segment number was already tracked and its state
	// was replaced, so callers counting ingest progress must not count it a
	// second time.
	New bool
	// Published is how many segments, in any representation of the period,
	// the commit made visible to players.
	Published int
	// Removed lists the files of segments that left the index in this commit,
	// expired or pushed out of a full ring, and were not reported before. It
	// is filled only when the retention deletes what expires; the caller
	// deletes them.
	Removed []string
}

// Commit records a newly written segment in ref's representation, creating
// the period, AdaptationSet and representation as needed and recording
// ref.MediaType, then publishes whatever the index's policy now allows and
// applies the index's retention.
func (ci *ChannelIndex) Commit(ref RepRef, seg SegmentState) CommitResult {
	ps := ci.Period(ref.PeriodID)
	as := ps.AS(ref.ASID)
	if ref.MediaType != "" {
		as.SetMediaType(ref.MediaType)
	}
	rep := as.rep(ref.RepID)
	isNew, evicted := rep.commit(seg)
	res := CommitResult{New: isNew}
	res.Published = ci.publish(ps, map[*RepresentationState]map[uint64]struct{}{rep: {seg.SegNo: {}}})
	res.Removed = ci.retain(ps, evicted)
	return res
}

// publishCommitted publishes what the policy allows of everything committed
// in ps. The rebuild commits a whole period first and publishes once, rather
// than running the barrier per segment, which would be quadratic in the
// period's length.
func (ci *ChannelIndex) publishCommitted(ps *PeriodState) {
	fresh := make(map[*RepresentationState]map[uint64]struct{})
	ps.ForEachRep(func(_, _ string, rep *RepresentationState) {
		for _, s := range rep.Committed() {
			if fresh[rep] == nil {
				fresh[rep] = make(map[uint64]struct{})
			}
			fresh[rep][s.SegNo] = struct{}{}
		}
	})
	ci.publish(ps, fresh)
}

// publish applies the index's policy to ps after fresh, the segments just
// committed there, and returns how many segments became visible.
// PublishImmediately publishes fresh itself; the A/V barrier ignores it and
// publishes whatever in the period it can now match.
func (ci *ChannelIndex) publish(ps *PeriodState, fresh map[*RepresentationState]map[uint64]struct{}) int {
	if ci.policy == PublishImmediately {
		n := 0
		for rep, segNos := range fresh {
			n += rep.markPublished(segNos)
		}
		return n
	}
	return ps.barrier.checkAndPublish()
}

// PeriodIDs returns the IDs of all known periods, including ones that hold no
// segment yet, in no particular order.
func (ci *ChannelIndex) PeriodIDs() []string {
	ci.mu.RLock()
	defer ci.mu.RUnlock()
	ids := make([]string, 0, len(ci.periods))
	for id := range ci.periods {
		ids = append(ids, id)
	}
	return ids
}

func (ci *ChannelIndex) Period(id string) *PeriodState {
	ci.mu.RLock()
	p, ok := ci.periods[id]
	ci.mu.RUnlock()
	if ok {
		return p
	}
	ci.mu.Lock()
	defer ci.mu.Unlock()
	if p, ok = ci.periods[id]; ok {
		return p
	}
	p = newPeriodState(id, ci.ringCap)
	ci.periods[id] = p
	return p
}

// The media types an AdaptationSet can carry, as stored on AdaptationState.
//
// These are declared here rather than reused from internal/mpd because the
// index is protocol-neutral — it holds HLS segments too, and hlsingest does not
// import the DASH parser at all. The DASH path converts mpd.MediaType to these
// strings; TestMediaTypeConstantsMatchMPD in internal/dashingest, the package
// that performs that conversion, pins the two vocabularies together.
//
// A mismatch would not fail to compile: barrier.go would simply stop
// recognising a track type, fall into its single-track-type path, and publish
// without A/V gating. Silent loss of alignment is the reason these are
// constants at all.
const (
	MediaVideo = "video"
	MediaAudio = "audio"
	MediaText  = "text"
)

// RepRef identifies one representation's position in the index.
type RepRef struct {
	PeriodID  string
	ASID      string
	RepID     string
	MediaType string // "" until the first segment of the AdaptationSet commits
}

// ForEachRep calls fn once for every representation in the index, taking the
// channel → period → AdaptationSet locks in that order.
//
// The nesting is the point: this index has three lock levels, and every caller
// that walked them by hand had to get the order right or risk a deadlock.
// Methods on the representation itself (Published, Committed, StatusCounts, …)
// take their own lock and are safe to call from fn; anything that locks the
// AdaptationSet — MediaType(), for one — is not, which is why the media type is
// passed in. fn must not add or remove periods, AdaptationSets, or reps.
func (ci *ChannelIndex) ForEachRep(fn func(ref RepRef, rep *RepresentationState)) {
	ci.mu.RLock()
	defer ci.mu.RUnlock()
	for periodID, ps := range ci.periods {
		ps.mu.RLock()
		for asID, as := range ps.adaptationSets {
			as.mu.RLock()
			mediaType := as.mediaType
			for repID, rep := range as.reps {
				fn(RepRef{PeriodID: periodID, ASID: asID, RepID: repID, MediaType: mediaType}, rep)
			}
			as.mu.RUnlock()
		}
		ps.mu.RUnlock()
	}
}

// ForEachRepUntil is ForEachRep with early termination: fn returns false to
// stop the walk.
//
// It exists because the hand-rolled walks that needed to bail out early had to
// unlock the period by hand on the return path, which is one forgotten
// statement away from a stuck index. Here the walk owns every lock, so an early
// exit cannot leak one. The same constraints as ForEachRep apply to fn.
func (ci *ChannelIndex) ForEachRepUntil(fn func(ref RepRef, rep *RepresentationState) bool) {
	ci.mu.RLock()
	defer ci.mu.RUnlock()
	for periodID, ps := range ci.periods {
		ps.mu.RLock()
		for asID, as := range ps.adaptationSets {
			as.mu.RLock()
			mediaType := as.mediaType
			for repID, rep := range as.reps {
				if !fn(RepRef{PeriodID: periodID, ASID: asID, RepID: repID, MediaType: mediaType}, rep) {
					as.mu.RUnlock()
					ps.mu.RUnlock()
					return
				}
			}
			as.mu.RUnlock()
		}
		ps.mu.RUnlock()
	}
}

// ForEachRep is the period-scoped sibling of ChannelIndex.ForEachRep, for
// callers that already hold a *PeriodState and only need the two levels below
// it. Same rule: fn runs with the AdaptationSet lock held, so the media type is
// passed in rather than fetched via as.MediaType().
func (ps *PeriodState) ForEachRep(fn func(asID, mediaType string, rep *RepresentationState)) {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	for asID, as := range ps.adaptationSets {
		as.mu.RLock()
		mediaType := as.mediaType
		for _, rep := range as.reps {
			fn(asID, mediaType, rep)
		}
		as.mu.RUnlock()
	}
}

// FindRep returns the representation at the given position, or nil if any level
// of the path is absent. Unlike Period/AS/Rep it creates nothing, so it is the
// right call for a read-only lookup.
func (ci *ChannelIndex) FindRep(periodID, asID, repID string) *RepresentationState {
	ci.mu.RLock()
	ps, ok := ci.periods[periodID]
	ci.mu.RUnlock()
	if !ok {
		return nil
	}
	ps.mu.RLock()
	as, ok := ps.adaptationSets[asID]
	ps.mu.RUnlock()
	if !ok {
		return nil
	}
	as.mu.RLock()
	defer as.mu.RUnlock()
	return as.reps[repID]
}

// PeriodState holds AdaptationSets for one period.
type PeriodState struct {
	mu             sync.RWMutex
	ID             string
	adaptationSets map[string]*AdaptationState
	// barrier publishes the period's segments under PublishAVBarrier.
	barrier *barrier
	// ringCap is the ring capacity of every representation created in the
	// period, taken from the index; 0 is unbounded.
	ringCap int

	// edgeSec is the furthest live edge the period has reached, markSec the
	// channel's advance when the period last received a commit, and drained
	// whether the period has since aged out whole. ChannelIndex.retainMu
	// guards all three.
	edgeSec, markSec float64
	drained          bool
	// trimSec is where the period's retained history starts, in seconds, once
	// trimmed says that TrimRep removed something from it; +Inf once none of
	// its representations holds a segment. ChannelIndex.retainMu guards both.
	trimSec float64
	trimmed bool
}

func newPeriodState(id string, ringCap int) *PeriodState {
	ps := &PeriodState{ID: id, adaptationSets: make(map[string]*AdaptationState), ringCap: ringCap}
	ps.barrier = newBarrier(ps, 0.5)
	return ps
}

func (ps *PeriodState) AS(id string) *AdaptationState {
	ps.mu.RLock()
	as, ok := ps.adaptationSets[id]
	ps.mu.RUnlock()
	if ok {
		return as
	}
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if as, ok = ps.adaptationSets[id]; ok {
		return as
	}
	as = &AdaptationState{ID: id, reps: make(map[string]*RepresentationState), ringCap: ps.ringCap}
	ps.adaptationSets[id] = as
	return as
}

// AdaptationState holds Representations for one AdaptationSet.
type AdaptationState struct {
	mu sync.RWMutex
	ID string
	// mediaType ("video" / "audio" / "text") is unexported because ingest
	// discovers it on the first committed segment while HTTP handlers and the
	// A/V barrier read it concurrently. Go through MediaType/SetMediaType, which
	// take the lock; code inside this package that already holds mu reads the
	// field directly.
	mediaType string
	reps      map[string]*RepresentationState
	// ringCap is the ring capacity of every representation created here.
	ringCap int
}

// MediaType returns the AdaptationSet's media type, or "" before the first
// segment has been committed. Do not call it while already holding as.mu.
func (as *AdaptationState) MediaType() string {
	as.mu.RLock()
	defer as.mu.RUnlock()
	return as.mediaType
}

// SetMediaType records the AdaptationSet's media type.
func (as *AdaptationState) SetMediaType(mediaType string) {
	as.mu.Lock()
	defer as.mu.Unlock()
	as.mediaType = mediaType
}

// rep returns the representation with this ID, creating it with a ring of
// the index's capacity on first use. Only Commit and the rebuild create one
// outside tests.
func (as *AdaptationState) rep(id string) *RepresentationState {
	as.mu.RLock()
	r, ok := as.reps[id]
	as.mu.RUnlock()
	if ok {
		return r
	}
	as.mu.Lock()
	defer as.mu.Unlock()
	if r, ok = as.reps[id]; ok {
		return r
	}
	r = &RepresentationState{ID: id, buf: NewRingBuffer(as.ringCap)}
	as.reps[id] = r
	return r
}

// RepresentationState holds the segment ring buffer for one representation.
type RepresentationState struct {
	mu  sync.Mutex
	ID  string
	buf *RingBuffer
	// first and last are the lowest and highest segment numbers this
	// representation has ever published. Unlike the ring they never shrink as
	// segments expire or are evicted, which is what lets output number a later
	// period's segments after this one's without the numbers moving as the
	// window slides. A restart recomputes them from what is on disk.
	//
	// Only publication widens them. A segment committed but never published —
	// its A/V partner never arrived before an origin reset — is not in any
	// playlist, and counting it would open a gap in the numbering at the
	// period boundary.
	first, last uint64
	seen        bool
	// discontinuities holds the number of every segment this representation
	// has published that begins with an origin discontinuity. Like the range
	// it outlives the ring: once such a segment leaves a live playlist,
	// EXT-X-DISCONTINUITY-SEQUENCE must still count its tag (RFC 8216
	// §6.2.2), and the segment itself is no longer there to say so.
	discontinuities map[uint64]struct{}
	// letGo is the highest segment number the index has let go of here,
	// pushed out of a full ring or expired. A number at or below it that the
	// ring does not hold left on purpose; fetching it back would only push
	// out another.
	letGo uint64
}

// recordPublished widens the lifetime range to seg and remembers a
// discontinuity it begins with. Caller holds rs.mu.
func (rs *RepresentationState) recordPublished(seg SegmentState) {
	if !rs.seen || seg.SegNo < rs.first {
		rs.first = seg.SegNo
	}
	if !rs.seen || seg.SegNo > rs.last {
		rs.last = seg.SegNo
	}
	rs.seen = true
	if seg.Discontinuity {
		if rs.discontinuities == nil {
			rs.discontinuities = make(map[uint64]struct{})
		}
		rs.discontinuities[seg.SegNo] = struct{}{}
	}
}

// SegNoRange returns the lowest and highest segment numbers this
// representation has ever published, and false if it has published none.
func (rs *RepresentationState) SegNoRange() (first, last uint64, ok bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.first, rs.last, rs.seen
}

// Discontinuities returns, in ascending order, the number of every segment
// this representation has ever published that begins with an origin
// discontinuity. A restart recomputes them from what is on disk.
func (rs *RepresentationState) Discontinuities() []uint64 {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if len(rs.discontinuities) == 0 {
		return nil
	}
	out := make([]uint64, 0, len(rs.discontinuities))
	for n := range rs.discontinuities {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

// commit records a newly written segment in the ring buffer, and reports
// whether its number was new and what a full ring pushed out to make room.
// Publication and retention are ChannelIndex.Commit's business.
func (rs *RepresentationState) commit(seg SegmentState) (isNew bool, evicted *SegmentState) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	seg.Status = StatusCommitted
	seg.CommitAt = time.Now()
	isNew, evicted = rs.buf.Push(seg)
	if evicted != nil {
		rs.letGo = max(rs.letGo, evicted.SegNo)
	}
	return isNew, evicted
}

// ringLowest returns the lowest segment number a full ring holds, and false
// for a ring that is not full (or unbounded).
func (rs *RepresentationState) ringLowest() (lowest uint64, full bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if !rs.buf.Full() {
		return 0, false
	}
	for i, s := range rs.buf.Snapshot() {
		if i == 0 || s.SegNo < lowest {
			lowest = s.SegNo
		}
	}
	return lowest, true
}

// letGoThrough raises letGo to segNo: the index let that number go on
// purpose.
func (rs *RepresentationState) letGoThrough(segNo uint64) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.letGo = max(rs.letGo, segNo)
}

// holdsPath reports whether one of the ring's segments is stored at path.
func (rs *RepresentationState) holdsPath(path string) bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for _, s := range rs.buf.Snapshot() {
		if s.Path == path {
			return true
		}
	}
	return false
}

// Published returns all segments currently in StatusPublished order by SegNo.
func (rs *RepresentationState) Published() []SegmentState {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	all := rs.buf.Snapshot()
	out := all[:0]
	for _, s := range all {
		if s.Status == StatusPublished {
			out = append(out, s)
		}
	}
	return out
}

// Committed returns all segments currently in StatusCommitted.
func (rs *RepresentationState) Committed() []SegmentState {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	all := rs.buf.Snapshot()
	out := all[:0]
	for _, s := range all {
		if s.Status == StatusCommitted {
			out = append(out, s)
		}
	}
	return out
}

// Held returns every segment still in the ring, whatever its status, ordered
// by SegNo with each IV copied. A segment in the ring counts as held even once
// it has expired: a watcher deciding what to fetch must not fetch one back
// that the index has only just let go of.
func (rs *RepresentationState) Held() []SegmentState {
	rs.mu.Lock()
	all := rs.buf.Snapshot()
	rs.mu.Unlock()
	slices.SortFunc(all, func(a, b SegmentState) int { return cmp.Compare(a.SegNo, b.SegNo) })
	for i := range all {
		all[i].IV = slices.Clone(all[i].IV)
	}
	return all
}

// LetGo returns the highest segment number this representation has let go
// on purpose, pushed out of a full ring or expired, or 0 if it has let none
// go.
func (rs *RepresentationState) LetGo() uint64 {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.letGo
}

// markPublished transitions the given segment numbers from StatusCommitted to
// StatusPublished, and returns how many it transitioned.
func (rs *RepresentationState) markPublished(segNos map[uint64]struct{}) int {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	n := 0
	rs.buf.UpdateWhere(func(s *SegmentState) {
		if _, ok := segNos[s.SegNo]; ok && s.Status == StatusCommitted {
			s.Status = StatusPublished
			rs.recordPublished(*s)
			n++
		}
	})
	return n
}

// expireBefore expires the published and committed segments whose EndSec is
// before cutoffSec. With collect it returns their non-empty paths, under the
// same lock as the status change, so each path is handed back exactly once.
func (rs *RepresentationState) expireBefore(cutoffSec float64, collect bool) []string {
	return rs.expireWhere(func(s *SegmentState) bool { return s.EndSec() < cutoffSec }, collect)
}

// expireAll expires every published and committed segment, as expireBefore
// does.
func (rs *RepresentationState) expireAll(collect bool) []string {
	return rs.expireWhere(func(*SegmentState) bool { return true }, collect)
}

func (rs *RepresentationState) expireWhere(due func(*SegmentState) bool, collect bool) []string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	var paths []string
	rs.buf.UpdateWhere(func(s *SegmentState) {
		if (s.Status == StatusPublished || s.Status == StatusCommitted) && due(s) {
			if collect && s.Path != "" {
				paths = append(paths, s.Path)
			}
			s.Status = StatusExpired
			rs.letGo = max(rs.letGo, s.SegNo)
		}
	})
	return paths
}

// StatusCounts returns the number of segments in each meaningful status bucket.
func (rs *RepresentationState) StatusCounts() (published, committed, expired int) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for _, s := range rs.buf.Snapshot() {
		switch s.Status {
		case StatusPublished:
			published++
		case StatusCommitted:
			committed++
		case StatusExpired:
			expired++
		}
	}
	return
}

// MaxSegNo returns the highest segment number tracked in this representation, or 0 if empty.
func (rs *RepresentationState) MaxSegNo() uint64 {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	var max uint64
	for _, s := range rs.buf.Snapshot() {
		if s.SegNo > max {
			max = s.SegNo
		}
	}
	return max
}
