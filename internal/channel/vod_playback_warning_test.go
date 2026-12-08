package channel

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/store"
)

// playbackLines are the vod_warnings that say a VOD plays shorter than it is
// stored.
func playbackLines(rt *channelRuntime) []string {
	var out []string
	for _, w := range rt.vod.warnings() {
		if strings.Contains(w, "into the VOD") {
			out = append(out, w)
		}
	}
	return out
}

// A VOD with a hole in its stored video says so in vod_warnings at each
// publication, and the line goes once a republication finds the hole filled:
// the group is replaced whole, as ADR-0004 says. A segment withheld in the
// middle of a Representation is such a hole until the refetch stores it.
func TestVODPlaybackWarningFollowsTheHole(t *testing.T) {
	m := managerForTransition(t)
	rt := registerRuntime(t, m, "ch", ModeVOD)
	dataDir := m.gwCfg.Store.DataDir
	seedClearPeriod(t, dataDir, "ch", "p")

	// Video segment 2 is the withheld one: not on disk when the VOD is
	// entered, stored before the republish. Segments 3 and 4 follow it.
	loc := exportLoc(dataDir, "ch", "p", clearReps[0])
	seg := loc.SegmentPath(2, store.ExtFMP4)
	aside := filepath.Join(t.TempDir(), "aside")
	if err := os.Rename(seg, aside); err != nil {
		t.Fatal(err)
	}
	vodCI := index.NewChannelIndex(publishPolicy(rt.Config()), index.Retention{})
	if err := index.RebuildFromDisk(vodCI, dataDir, "ch"); err != nil {
		t.Fatal(err)
	}
	rt.enterVOD(vodCI, false)

	if _, whole := m.publishVOD(context.Background(), rt, publishConverted); !whole {
		t.Fatal("conversion publication not whole")
	}
	got := playbackLines(rt)
	if len(got) == 0 || !strings.HasPrefix(got[0], "DASH manifest ends ") || !strings.Contains(got[0], `in period "p"`) {
		t.Fatalf("after publishing a VOD with a hole, playback warnings = %q, want the DASH manifest's end", got)
	}

	if err := os.Rename(aside, seg); err != nil {
		t.Fatal(err)
	}
	if _, whole := m.publishVOD(context.Background(), rt, publishRefetched); !whole {
		t.Fatal("refetched publication not whole")
	}
	if got := playbackLines(rt); len(got) != 0 {
		t.Errorf("after the hole was filled, playback warnings = %q, want none", got)
	}
}

// Each group of vod_warnings is replaced on its own: recording the playback
// lines leaves the transition and manifest lines in place, and recording
// those leaves the playback lines.
func TestVODWarningGroupsAreRecordedApart(t *testing.T) {
	v := newChannelVOD()
	v.recordWarnings(transitionWarnings, []string{"t"})
	v.recordWarnings(manifestWarnings, []string{"m"})
	v.recordWarnings(playbackWarnings, []string{"p"})
	if got, want := strings.Join(v.warnings(), ","), "t,m,p"; got != want {
		t.Fatalf("warnings = %q, want %q", got, want)
	}

	v.recordWarnings(playbackWarnings, nil)
	if got, want := strings.Join(v.warnings(), ","), "t,m"; got != want {
		t.Errorf("after clearing playback, warnings = %q, want %q", got, want)
	}
	v.recordWarnings(playbackWarnings, []string{"p2"})
	v.recordWarnings(transitionWarnings, nil)
	v.recordWarnings(manifestWarnings, []string{"m2"})
	if got, want := strings.Join(v.warnings(), ","), "m2,p2"; got != want {
		t.Errorf("after recording the others, warnings = %q, want %q", got, want)
	}
}
