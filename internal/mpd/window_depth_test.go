package mpd

import (
	"testing"
	"time"
)

// WindowDepth is the timeShiftBufferDepth, and 30 s when the MPD names none.
func TestWindowDepth(t *testing.T) {
	for _, c := range []struct {
		name  string
		depth time.Duration
		want  time.Duration
	}{
		{"named", 4 * time.Second, 4 * time.Second},
		{"absent", 0, 30 * time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := &ParsedMPD{TimeShiftBufferDepth: c.depth}
			if got := p.WindowDepth(); got != c.want {
				t.Errorf("WindowDepth = %v, want %v", got, c.want)
			}
			// 2 s segments: the window holds depth/2 of them.
			if got, want := windowSegments(p, 2, 1), uint64(c.want/(2*time.Second)); got != want {
				t.Errorf("windowSegments = %d, want %d", got, want)
			}
		})
	}
}
