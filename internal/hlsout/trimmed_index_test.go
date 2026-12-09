package hlsout

import (
	"fmt"
	"slices"
	"strconv"
	"testing"

	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/index/indextest"
)

// trimmedTimeline publishes periods into an index that Trims, trims period
// p0's representation v0 through trimThrough (0 trims nothing), and reads
// the Timeline the playlists read.
func trimmedTimeline(t *testing.T, trimThrough uint64, periods ...testPeriod) []index.TimelinePeriod {
	t.Helper()
	ci := index.NewChannelIndex(index.PublishImmediately, index.Retention{Trims: true})
	var order []string
	for _, p := range periods {
		ref := index.RepRef{PeriodID: p.id, ASID: "0", RepID: "v0"}
		indextest.Publish(t, ci, indextest.Segs(ref, p.segs...)...)
		order = append(order, p.id)
	}
	if trimThrough > 0 {
		ci.TrimRep(index.RepRef{PeriodID: periods[0].id, ASID: "0", RepID: "v0"}, trimThrough)
	}
	return ci.Timeline("v0", order)
}

// A media playlist built from a trimmed index lists exactly the kept
// segments, and its media sequence rises by the number removed, so a player
// that had the old playlist sees the front slide.
func TestMediaPlaylistOfATrimmedIndex(t *testing.T) {
	segs := func() []index.SegmentState { return segRange(1, 10) }
	before := string(Media(trimmedTimeline(t, 0, testPeriod{id: "p0", segs: segs()}), mediaOpts()))
	after := string(Media(trimmedTimeline(t, 4, testPeriod{id: "p0", segs: segs()}), mediaOpts()))

	listed := func(out string) []string { return playlistSegments(out) }
	var want, wantBefore []string
	for n := 1; n <= 10; n++ {
		wantBefore = append(wantBefore, fmt.Sprintf("/segments/p0/v0/%d.ts", n))
		if n > 4 {
			want = append(want, fmt.Sprintf("/segments/p0/v0/%d.ts", n))
		}
	}
	if got := listed(before); !slices.Equal(got, wantBefore) {
		t.Fatalf("untrimmed lists %v", got)
	}
	if got := listed(after); !slices.Equal(got, want) {
		t.Errorf("trimmed lists %v, want %v", got, want)
	}
	seqBefore, _ := strconv.Atoi(tagValue(t, before, "#EXT-X-MEDIA-SEQUENCE"))
	seqAfter, _ := strconv.Atoi(tagValue(t, after, "#EXT-X-MEDIA-SEQUENCE"))
	if seqBefore != 1 || seqAfter != seqBefore+4 {
		t.Errorf("media sequence %d then %d, want 1 then 5: it rises by the 4 removed", seqBefore, seqAfter)
	}
}

// Trimming the front of one period leaves the numbers of the periods after
// it where they were, and the discontinuity count: a later period is
// numbered from the earlier one's lifetime range, which a trim never shrinks.
func TestTrimmingAnEarlierPeriodDoesNotRenumberALaterOne(t *testing.T) {
	withInit := func(segs []index.SegmentState) []index.SegmentState {
		for i := range segs {
			segs[i].InitPath = "init.mp4"
		}
		return segs
	}
	build := func(through uint64) string {
		return string(Media(trimmedTimeline(t, through,
			testPeriod{id: "0", segs: withInit(segRange(100, 104))},
			testPeriod{id: "1", segs: withInit(segRange(0, 2))},
		), mediaOpts()))
	}
	// number is the media sequence number of period 1's first segment.
	number := func(out string) int {
		seq, _ := strconv.Atoi(tagValue(t, out, "#EXT-X-MEDIA-SEQUENCE"))
		for i, s := range playlistSegments(out) {
			if s == "/segments/1/v0/0.ts" {
				return seq + i
			}
		}
		t.Fatalf("period 1 is not listed:\n%s", out)
		return 0
	}
	before, after := build(0), build(102)
	if a, b := number(before), number(after); a != 105 || b != 105 {
		t.Errorf("period 1 starts at %d, then %d after a trim of period 0; want 105 both times", a, b)
	}
	if got := tagValue(t, after, "#EXT-X-MEDIA-SEQUENCE"); got != "103" {
		t.Errorf("media sequence %s, want 103", got)
	}
	want := []string{"/segments/0/v0/103.ts", "/segments/0/v0/104.ts", "/segments/1/v0/0.ts", "/segments/1/v0/1.ts", "/segments/1/v0/2.ts"}
	if got := playlistSegments(after); !slices.Equal(got, want) {
		t.Errorf("lists %v, want %v", got, want)
	}
	if a, b := tagValue(t, before, "#EXT-X-DISCONTINUITY-SEQUENCE"), tagValue(t, after, "#EXT-X-DISCONTINUITY-SEQUENCE"); a != b {
		t.Errorf("discontinuity sequence %q then %q", a, b)
	}
}
