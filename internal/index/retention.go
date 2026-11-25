package index

import "time"

// liveRingCapacity is how many segments a bounded index holds per
// representation. A segment pushed out of a full ring has left the index
// however recent it is.
const liveRingCapacity = 120

// Window is a live channel's sliding window, measured back from a period's
// live edge in media time.
//
// It is the one definition of the window's arithmetic: the DASH manifest, the
// HLS playlists and expiry all read it, so they cannot disagree about where
// the window starts.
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
}
