package dashingest

import (
	"context"
	"os"
	"slices"
	"testing"

	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/store"
)

const trimTS = 90000

// writeTrimmedDisk stores segments 1..last of period p0's video v0 as an
// earlier run would have, MPEG-TS files with a sidecar record each, then
// removes the files of 1..trimmed, as a trim does, leaving their records.
func writeTrimmedDisk(t *testing.T, dir string, last, trimmed uint64) {
	t.Helper()
	loc := store.RepLocation{DataDir: dir, ChannelID: "ch", PeriodID: "p0", MediaType: "video", ASID: "0", RepID: "v0"}
	for n := uint64(1); n <= last; n++ {
		if err := store.Write(loc.SegmentPath(n, store.ExtTS), []byte{0x47, byte(n)}); err != nil {
			t.Fatal(err)
		}
		m := store.SegmentMeta{SegNo: n, StartPTS: int64(n-1) * 2 * trimTS, EndPTS: int64(n) * 2 * trimTS, Timescale: trimTS}
		if err := loc.AppendRecord(m); err != nil {
			t.Fatal(err)
		}
	}
	for n := uint64(1); n <= trimmed; n++ {
		if err := os.Remove(loc.SegmentPath(n, store.ExtTS)); err != nil {
			t.Fatal(err)
		}
	}
}

// After a restart, the segments an earlier run trimmed are not fetched
// again, though the origin's MPD still lists them: the rebuilt index of a
// channel that trims lets them go. The next number above the highest held is
// still wanted, and so are the ones the origin has since added. An index
// that does not trim has no such memory, and fetches the trimmed numbers
// back, which is why the rebuild must seed it (S2).
func TestRestartAfterATrimFetchesNoTrimmedSegment(t *testing.T) {
	for _, tc := range []struct {
		name string
		ret  index.Retention
		want []uint64
	}{
		{"trims", index.Retention{Trims: true}, seq(11, 16)},
		{"keeps everything (the gap it would refill)", index.Retention{}, slices.Concat(seq(1, 4), seq(11, 16))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeTrimmedDisk(t, dir, 10, 4)
			ci := index.NewChannelIndex(index.PublishImmediately, tc.ret)
			if err := index.RebuildFromDisk(ci, dir, "ch"); err != nil {
				t.Fatal(err)
			}
			if got := heldNumbers(ci); !slices.Equal(got, seq(5, 10)) {
				t.Fatalf("rebuilt index holds %v, want 5..10", got)
			}

			// The origin lists 1..16, as one whose DVR window reaches back
			// to where the gateway began.
			w, broker := newRestartWatcher(ci)
			w.processMPD(context.Background(), liveMPD(t, ast0, 1, 16), nil)
			got := drain(broker)["p0"]
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Errorf("queued %v, want %v", got, tc.want)
			}
		})
	}
}

func heldNumbers(ci *index.ChannelIndex) []uint64 {
	var out []uint64
	for _, s := range ci.FindRep("p0", "0", "v0").Held() {
		out = append(out, s.SegNo)
	}
	return out
}

// The same through the planning function itself: a trimmed number is not
// wanted once the index is rebuilt, a gap above the lowest held is, and the
// number above the highest held is.
func TestWantsAfterARebuildOfATrimmedChannel(t *testing.T) {
	dir := t.TempDir()
	writeTrimmedDisk(t, dir, 10, 4)
	loc := store.RepLocation{DataDir: dir, ChannelID: "ch", PeriodID: "p0", MediaType: "video", ASID: "0", RepID: "v0"}
	if err := os.Remove(loc.SegmentPath(7, store.ExtTS)); err != nil { // a gap
		t.Fatal(err)
	}
	ci := index.NewChannelIndex(index.PublishImmediately, index.Retention{Trims: true})
	if err := index.RebuildFromDisk(ci, dir, "ch"); err != nil {
		t.Fatal(err)
	}
	key := repKey("ch", "p0", "0", "v0")
	h := readHoldings("ch", ci, map[string]uint64{key: 10}) // enqueued: what the watcher seeds
	for n, want := range map[uint64]bool{1: false, 4: false, 5: false, 7: true, 10: false, 11: true} {
		if got := h.wants(key, n); got != want {
			t.Errorf("wants(%d) = %v, want %v", n, got, want)
		}
	}
}

// A representation a trim emptied is not in the holdings at all, so the
// watcher takes everything the origin lists for it as new: it would fetch
// the whole representation back. The trimmer therefore keeps one segment in
// every representation of a period it lists.
func TestReadHoldingsSkipsAnEmptyRepresentation(t *testing.T) {
	ci := index.NewChannelIndex(index.PublishImmediately, index.Retention{Trims: true})
	ref := index.RepRef{PeriodID: "p0", ASID: "0", RepID: "v0", MediaType: index.MediaVideo}
	for n := uint64(1); n <= 3; n++ {
		ci.Commit(ref, index.SegmentState{SegNo: n, StartPTS: int64(n) * trimTS, EndPTS: int64(n+1) * trimTS, Timescale: trimTS})
	}
	ci.TrimRep(ref, 3)
	h := readHoldings("ch", ci, nil)
	key := repKey("ch", "p0", "0", "v0")
	if _, ok := h[key]; ok {
		t.Fatalf("an empty representation has holdings: %+v", h[key])
	}
	if !h.wants(key, 2) {
		t.Error("the trimmed segment 2 is not wanted, which the emptied representation's missing holdings would make it")
	}
}
