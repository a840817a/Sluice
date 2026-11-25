package indextest_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/index/indextest"
)

// recorder is a testing.TB whose Fatalf records the message and stops the
// goroutine the way the real one does.
type recorder struct {
	testing.TB
	failed string
}

type stopped struct{}

func (r *recorder) Helper() {}
func (r *recorder) Fatalf(format string, args ...any) {
	r.failed = fmt.Sprintf(format, args...)
	panic(stopped{})
}

func publish(t *testing.T, ci *index.ChannelIndex, segs ...indextest.Seg) (failed string) {
	t.Helper()
	r := &recorder{TB: t}
	defer func() {
		if v := recover(); v != nil {
			if _, ok := v.(stopped); !ok {
				panic(v)
			}
			failed = r.failed
		}
	}()
	indextest.Publish(r, ci, segs...)
	return ""
}

// Video commits under the A/V barrier while the period's audio has no segment
// yet, so the video segment is held back and the fixture must say so rather
// than hand the test an index that serves nothing.
func TestPublishFailsOnAHeldBackSegment(t *testing.T) {
	video := index.RepRef{PeriodID: "p", ASID: "0", RepID: "v", MediaType: index.MediaVideo}
	audio := index.RepRef{PeriodID: "p", ASID: "1", RepID: "a", MediaType: index.MediaAudio}
	seg := index.SegmentState{SegNo: 7, EndPTS: 1, Timescale: 1}

	ci := index.NewChannelIndex(index.PublishAVBarrier, index.Retention{})
	ci.Period("p").AS("1").SetMediaType(index.MediaAudio)
	got := publish(t, ci, indextest.Segs(video, seg)...)
	if !strings.Contains(got, "[7]") {
		t.Fatalf("Publish of a held-back segment reported %q, want a failure naming segment 7", got)
	}

	ci = index.NewChannelIndex(index.PublishAVBarrier, index.Retention{})
	got = publish(t, ci, append(indextest.Segs(video, seg), indextest.Segs(audio, seg)...)...)
	if got != "" {
		t.Fatalf("Publish of a matched pair failed: %s", got)
	}
	if n := len(ci.Snapshot().Published("p", "0", "v")); n != 1 {
		t.Fatalf("published video segments = %d, want 1", n)
	}
}
