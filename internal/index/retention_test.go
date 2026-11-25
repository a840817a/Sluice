package index

import (
	"testing"
	"time"
)

// The window's arithmetic, with no index involved: given a live edge, where
// the window ends and starts, and how much media time it spans.
func TestWindow(t *testing.T) {
	tests := []struct {
		name         string
		w            Window
		liveEdge     float64
		wantSafeEdge float64
		wantStart    float64
		wantSpan     time.Duration
	}{
		{
			name:     "live edge behind the window",
			w:        Window{Depth: 12 * time.Second, SafeEdge: 3 * time.Second},
			liveEdge: 30, wantSafeEdge: 27, wantStart: 15, wantSpan: 15 * time.Second,
		},
		{
			name:     "safe edge widens the window",
			w:        Window{Depth: 12 * time.Second, SafeEdge: 10 * time.Second},
			liveEdge: 30, wantSafeEdge: 20, wantStart: 8, wantSpan: 22 * time.Second,
		},
		{
			name:     "no safe edge",
			w:        Window{Depth: 12 * time.Second},
			liveEdge: 30, wantSafeEdge: 30, wantStart: 18, wantSpan: 12 * time.Second,
		},
		{
			// A negative safe edge does not push the window past the live edge.
			name:     "negative safe edge is ignored",
			w:        Window{Depth: 12 * time.Second, SafeEdge: -3 * time.Second},
			liveEdge: 30, wantSafeEdge: 30, wantStart: 18, wantSpan: 9 * time.Second,
		},
		{
			name:     "no window configured",
			w:        Window{SafeEdge: 3 * time.Second},
			liveEdge: 30, wantSafeEdge: 27, wantStart: 27, wantSpan: 3 * time.Second,
		},
		{
			// Nothing published yet: the start lands in negative time.
			name:     "no live edge yet",
			w:        Window{Depth: 12 * time.Second, SafeEdge: 3 * time.Second},
			liveEdge: 0, wantSafeEdge: -3, wantStart: -15, wantSpan: 15 * time.Second,
		},
		{
			name:     "window longer than the stream so far",
			w:        Window{Depth: 60 * time.Second, SafeEdge: 3 * time.Second},
			liveEdge: 30, wantSafeEdge: 27, wantStart: -33, wantSpan: 63 * time.Second,
		},
		{
			name:     "start exactly at zero",
			w:        Window{Depth: 30 * time.Second},
			liveEdge: 30, wantSafeEdge: 30, wantStart: 0, wantSpan: 30 * time.Second,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.w.SafeEdgeSec(tc.liveEdge); got != tc.wantSafeEdge {
				t.Errorf("SafeEdgeSec(%v) = %v, want %v", tc.liveEdge, got, tc.wantSafeEdge)
			}
			if got := tc.w.StartSec(tc.liveEdge); got != tc.wantStart {
				t.Errorf("StartSec(%v) = %v, want %v", tc.liveEdge, got, tc.wantStart)
			}
			if got := tc.w.Span(); got != tc.wantSpan {
				t.Errorf("Span() = %v, want %v", got, tc.wantSpan)
			}
		})
	}
}
