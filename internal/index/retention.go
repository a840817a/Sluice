package index

import (
	"math"
	"time"
)

// liveRingCapacity is how many segments a bounded index holds per
// representation. A segment pushed out of a full ring has left the index
// however recent it is.
const liveRingCapacity = 120

// LiveRingCapacity is liveRingCapacity, for those who bound what they keep
// of a representation by what its index can hold.
const LiveRingCapacity = liveRingCapacity

// Window is a live channel's sliding window, measured back from a live edge
// in media time.
//
// It holds the two numbers and their arithmetic, not one rule. Each reader
// applies them its own way, on purpose:
//   - Expiry measures the edge per period, from the newest published segment
//     of any Representation, and drops what ends before StartSec. A period
//     that stopped receiving segments goes whole once the channel has moved
//     a window's span past it.
//   - The DASH manifest (manifest.projectPublishedSegments) measures the edge
//     per Representation and filters by SafeEdgeSec and StartSec. While the
//     stream is younger than SafeEdge, or when the filter leaves nothing, it
//     lists every published segment. A channel that keeps
//     all segments advertises a 24-hour Depth.
//   - The HLS playlists ignore SafeEdge, which exists for DASH players that
//     find the edge by clock: a playlist lists only stored segments. They turn
//     Depth into a segment count by target duration, at least three (RFC 8216
//     §6.2.2), and list everything for a channel that keeps all segments.
//
// None of them can list a segment expiry removed: they read only what the
// index still publishes.
type Window struct {
	// Depth is how far behind the safe edge the window reaches. Zero means no
	// window: nothing ages out.
	Depth time.Duration
	// SafeEdge holds back the newest media from players, so they do not
	// request a segment the origin is still producing.
	SafeEdge time.Duration
}

// SafeEdgeSec returns where the window ends for a period whose newest
// published media ends at liveEdgeSec.
func (w Window) SafeEdgeSec(liveEdgeSec float64) float64 {
	if w.SafeEdge > 0 {
		return liveEdgeSec - w.SafeEdge.Seconds()
	}
	return liveEdgeSec
}

// StartSec returns where the window starts for a period whose newest published
// media ends at liveEdgeSec. It can be zero or negative while the stream is
// younger than its window.
func (w Window) StartSec(liveEdgeSec float64) float64 {
	return w.SafeEdgeSec(liveEdgeSec) - w.Depth.Seconds()
}

// Span returns how much media time the window covers back from the live edge.
func (w Window) Span() time.Duration {
	return w.Depth + w.SafeEdge
}

// Retention is what an index keeps. The zero value keeps everything: an
// unbounded ring and no expiry, which the VOD index and a channel that keeps
// all its segments use.
type Retention struct {
	// Bounded caps each representation's ring and ages segments out of
	// Window. Window and DeleteExpired mean nothing without it.
	Bounded bool
	Window  Window
	// DeleteExpired reports the files of segments that leave the index, so
	// the caller can delete them.
	DeleteExpired bool
	// Trims marks an unbounded index that something outside cuts, one
	// representation at a time (TrimRep). Until then it behaves exactly as
	// the zero value does: nothing evicts, nothing expires, and a rebuild
	// collects nothing. It excludes Bounded.
	Trims bool
}

// retain applies the index's retention after a commit to ps has been
// published; evicted is what that commit pushed out of a full ring. It
// returns the paths to delete, and is called with no lock of the index held.
//
// A period's window is measured from its own live edge, so ps ages out what
// fell behind its window. A period the origin stopped sending to has no edge
// that moves; it ages out whole once the channel has advanced a window's
// span of media time since its last commit. Period IDs say nothing about
// order, so progress, not position, decides that the period is behind.
func (ci *ChannelIndex) retain(ps *PeriodState, evicted *SegmentState) []string {
	r := ci.retention
	if !r.Bounded {
		return nil
	}
	ci.retainMu.Lock()
	defer ci.retainMu.Unlock()

	removed := ci.takeSurplus()
	if evicted != nil && evicted.Status != StatusExpired && r.DeleteExpired && evicted.Path != "" {
		removed = append(removed, evicted.Path)
	}

	edge := ps.publishedEdgeSec()
	if ps.edgeSec > 0 && edge > ps.edgeSec {
		ci.advanced += edge - ps.edgeSec
	}
	ps.edgeSec = max(ps.edgeSec, edge)
	ps.markSec = ci.advanced
	ps.drained = false

	if r.Window.Depth <= 0 {
		return removed
	}
	if cutoff := r.Window.StartSec(edge); edge > 0 && cutoff > 0 {
		ps.ForEachRep(func(_, _ string, rep *RepresentationState) {
			removed = append(removed, rep.expireBefore(cutoff, r.DeleteExpired)...)
		})
	}
	span := r.Window.Span().Seconds()
	ci.mu.RLock()
	defer ci.mu.RUnlock()
	for _, q := range ci.periods {
		if q == ps || q.drained || ci.advanced-q.markSec < span {
			continue
		}
		q.ForEachRep(func(_, _ string, rep *RepresentationState) {
			removed = append(removed, rep.expireAll(r.DeleteExpired)...)
		})
		q.drained = true
	}
	return removed
}

// takeSurplus hands over the files a rebuild let go, once, minus any the
// ring holds again by now: a segment fetched back into the ring after the
// rebuild has its file rewritten and must not be deleted. Caller holds
// retainMu.
func (ci *ChannelIndex) takeSurplus() []string {
	if len(ci.surplus) == 0 {
		return nil
	}
	var paths []string
	for _, f := range ci.surplus {
		if !f.rep.holdsPath(f.path) {
			paths = append(paths, f.path)
		}
	}
	ci.surplus = nil
	return paths
}

// RetainedSince reports, for period id of a bounded index, the media time
// in seconds before which retain lets the period's segments go: the start
// of its window at the latest live edge it reached, 0 with no window, or
// +Inf once it let the whole period go. It reports false for an unbounded
// index, a period it does not know, and one with no live edge yet.
//
// For an index that Trims it is where TrimRep left the period's history,
// as trimmedSince says: 0 for a period nothing was trimmed from, so a
// caller dropping what lies before it drops nothing.
func (ci *ChannelIndex) RetainedSince(id string) (float64, bool) {
	r := ci.retention
	if !r.Bounded && !r.Trims {
		return 0, false
	}
	if r.Trims {
		return ci.trimmedSince(id)
	}
	ci.mu.RLock()
	ps, ok := ci.periods[id]
	ci.mu.RUnlock()
	if !ok {
		return 0, false
	}
	ci.retainMu.Lock()
	defer ci.retainMu.Unlock()
	switch {
	case ps.drained:
		return math.Inf(1), true
	case ps.edgeSec <= 0:
		return 0, false
	case r.Window.Depth <= 0:
		return 0, true
	}
	return max(r.Window.StartSec(ps.edgeSec), 0), true
}

// publishedEdgeSec returns the latest EndSec of the period's published
// segments, or 0 if none is published.
func (ps *PeriodState) publishedEdgeSec() float64 {
	edge := 0.0
	ps.ForEachRep(func(_, _ string, rep *RepresentationState) {
		for _, s := range rep.Published() {
			edge = max(edge, s.EndSec())
		}
	})
	return edge
}
