package index

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/a840817a/sluice/internal/store"
)

var surplusLoc = func(dir string) store.RepLocation {
	return store.RepLocation{DataDir: dir, ChannelID: "ch", PeriodID: "0", MediaType: "video", ASID: "0", RepID: "v0"}
}

var surplusRef = RepRef{PeriodID: "0", ASID: "0", RepID: "v0", MediaType: "video"}

// writeSurplusRep stores an MPEG-TS file for every number in readable, with
// a sidecar record so the rebuild can place it, and one for every number in
// unreadable, with none: the rebuild cannot place it.
func writeSurplusRep(t *testing.T, dir string, readable, unreadable []uint64) {
	t.Helper()
	loc := surplusLoc(dir)
	for _, n := range readable {
		if err := store.Write(loc.SegmentPath(n, store.ExtTS), []byte{0x47, byte(n)}); err != nil {
			t.Fatal(err)
		}
		m := store.SegmentMeta{SegNo: n, StartPTS: int64(n) * 2 * tsTimescale, EndPTS: int64(n+1) * 2 * tsTimescale, Timescale: tsTimescale}
		if err := loc.AppendRecord(m); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range unreadable {
		if err := store.Write(loc.SegmentPath(n, store.ExtTS), []byte{0x47, byte(n)}); err != nil {
			t.Fatal(err)
		}
	}
}

func span(from, to uint64) []uint64 {
	var out []uint64
	for n := from; n <= to; n++ {
		out = append(out, n)
	}
	return out
}

func without(nos []uint64, drop ...uint64) []uint64 {
	var out []uint64
	for _, n := range nos {
		if !slices.Contains(drop, n) {
			out = append(out, n)
		}
	}
	return out
}

func segPath(dir string, n uint64) string {
	return surplusLoc(dir).SegmentPath(n, store.ExtTS)
}

// commitNext commits segment n, stored at path, and returns what that commit
// reports for deletion, sorted.
func commitNext(ci *ChannelIndex, dir string, n uint64) []string {
	res := ci.Commit(surplusRef, SegmentState{
		SegNo: n, Path: segPath(dir, n), StartPTS: int64(n) * 2 * tsTimescale, EndPTS: int64(n+1) * 2 * tsTimescale, Timescale: tsTimescale,
	})
	out := slices.Clone(res.Removed)
	slices.Sort(out)
	return out
}

func paths(dir string, nos ...uint64) []string {
	var out []string
	for _, n := range nos {
		out = append(out, segPath(dir, n))
	}
	slices.Sort(out)
	return out
}

func windowDeleting() Retention {
	return Retention{Bounded: true, DeleteExpired: true}
}

// A full ring collects what it evicted while the rebuild ran, and the files
// below it that the rebuild could not place; a file inside the ring's range
// stays. The next Commit reports them, once, and the rebuild reports nothing.
//
// Numbers 1000..1201 minus 1080 and 1150 are readable: 200 segments, so the
// ring holds the newest 120 (1081..1201 without 1150) and 1000..1079 are
// evicted. 1080 and 5 are unreadable below the ring; 1150 is unreadable inside it.
func TestRebuildCollectsWhatALiveRingLetsGo(t *testing.T) {
	dir := t.TempDir()
	readable := without(span(1000, 1201), 1080, 1150)
	writeSurplusRep(t, dir, readable, []uint64{5, 1080, 1150})

	ci := NewChannelIndex(PublishImmediately, windowDeleting())
	if err := RebuildFromDisk(ci, dir, "ch"); err != nil {
		t.Fatal(err)
	}
	rep := ci.FindRep("0", "0", "v0")
	held := rep.Held()
	if len(held) != LiveRingCapacity || held[0].SegNo != 1081 {
		t.Fatalf("ring holds %d segments from %d, want %d from 1081", len(held), held[0].SegNo, LiveRingCapacity)
	}
	if got := rep.LetGo(); got != 1080 {
		t.Errorf("letGo = %d, want 1080: the highest number collected, an unreadable one above every evicted", got)
	}
	if _, err := os.Stat(segPath(dir, 5)); err != nil {
		t.Errorf("the rebuild itself deleted a file: %v", err)
	}

	// The commit pushes 1081, the oldest held, out as well.
	want := paths(dir, append(append(span(1000, 1079), 5, 1080), 1081)...)
	if got := commitNext(ci, dir, 1202); !slices.Equal(got, want) {
		t.Errorf("first commit removes %d paths, want %d:\n got %v\nwant %v", len(got), len(want), got, want)
	}
	if got := commitNext(ci, dir, 1203); !slices.Equal(got, paths(dir, 1082)) {
		t.Errorf("second commit removes %v, want only the ring's own eviction 1082", got)
	}
}

// The ring holds a collected number again before the next Commit: the file
// was written anew and stays. Segments reach the index only after their file
// is written, so a path the ring holds is a file somebody just stored.
func TestRebuildKeepsACollectedFileTheRingHoldsAgain(t *testing.T) {
	dir := t.TempDir()
	writeSurplusRep(t, dir, without(span(1000, 1201), 1080, 1150), []uint64{5, 1080, 1150})
	ci := NewChannelIndex(PublishImmediately, windowDeleting())
	if err := RebuildFromDisk(ci, dir, "ch"); err != nil {
		t.Fatal(err)
	}
	// The commit of 1080 is the next commit: it pushes 1081 out.
	want := paths(dir, append(span(1000, 1079), 5, 1081)...)
	if got := commitNext(ci, dir, 1080); !slices.Equal(got, want) {
		t.Errorf("commit of a collected number removes %v, want %v without 1080", got, want)
	}
	held := ci.FindRep("0", "0", "v0").Held()
	if held[0].SegNo != 1080 {
		t.Errorf("ring's lowest is %d, want the re-committed 1080", held[0].SegNo)
	}
}

// A ring that is not full collects nothing: files the rebuild could not
// place are not shown to be surplus.
func TestRebuildCollectsNothingFromAShortRing(t *testing.T) {
	dir := t.TempDir()
	writeSurplusRep(t, dir, span(1000, 1000+LiveRingCapacity-2), []uint64{5, 6, 999})
	ci := NewChannelIndex(PublishImmediately, windowDeleting())
	if err := RebuildFromDisk(ci, dir, "ch"); err != nil {
		t.Fatal(err)
	}
	rep := ci.FindRep("0", "0", "v0")
	if n := len(rep.Held()); n != LiveRingCapacity-1 {
		t.Fatalf("ring holds %d, want %d (not full)", n, LiveRingCapacity-1)
	}
	if rep.LetGo() != 0 {
		t.Errorf("letGo = %d over a short ring, want 0", rep.LetGo())
	}
	// One more segment fills the ring without evicting.
	if got := commitNext(ci, dir, 2000); len(got) != 0 {
		t.Errorf("commit removes %v, want nothing", got)
	}
}

// Only a bounded index that deletes what expires collects: the same
// directory under every other retention reports nothing at any commit.
func TestRebuildCollectsNothingUnlessBoundedAndDeleting(t *testing.T) {
	for name, r := range map[string]Retention{
		"unbounded (all, limited, VOD, refetch)": {},
		"unbounded, flags set":                   {DeleteExpired: true},
		"window, cleanup disabled":               {Bounded: true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeSurplusRep(t, dir, without(span(1000, 1201), 1080, 1150), []uint64{5, 1080, 1150})
			ci := NewChannelIndex(PublishImmediately, r)
			if err := RebuildFromDisk(ci, dir, "ch"); err != nil {
				t.Fatal(err)
			}
			if got := commitNext(ci, dir, 1202); len(got) != 0 {
				t.Errorf("commit removes %v, want nothing", got)
			}
			if got := commitNext(ci, dir, 1203); len(got) != 0 {
				t.Errorf("next commit removes %v, want nothing", got)
			}
		})
	}
}

// A representation the rebuild could not read collects nothing: an fMP4 one
// whose init is missing is absent from the index, whatever is on disk, and
// later commits to it report nothing below what they push out themselves.
func TestRebuildCollectsNothingFromARepWithoutAnInit(t *testing.T) {
	dir := t.TempDir()
	loc := surplusLoc(dir)
	for n := uint64(1); n <= 200; n++ {
		if err := store.Write(loc.SegmentPath(n, store.ExtFMP4), minimalFMP4(n*2000)); err != nil {
			t.Fatal(err)
		}
	}
	ci := NewChannelIndex(PublishImmediately, windowDeleting())
	if err := RebuildFromDisk(ci, dir, "ch"); err != nil {
		t.Fatal(err)
	}
	if rep := ci.FindRep("0", "0", "v0"); rep != nil && len(rep.Held()) != 0 {
		t.Fatalf("a rep with no init was rebuilt: %d held", len(rep.Held()))
	}
	for n := uint64(201); n <= 205; n++ {
		if got := commitNext(ci, dir, n); len(got) != 0 {
			t.Fatalf("commit %d removes %v, want nothing", n, got)
		}
	}
	if got := ci.FindRep("0", "0", "v0").LetGo(); got != 0 {
		t.Errorf("letGo = %d, want 0", got)
	}
}

// The rebuild removes .tmp- files from the representation directories it
// reads and from nowhere else.
func TestRebuildSweepsTempFilesOfRepresentationsOnly(t *testing.T) {
	dir := t.TempDir()
	writeSurplusRep(t, dir, span(1, 5), nil)
	loc := surplusLoc(dir)
	repTmp := filepath.Join(loc.Dir(), ".tmp-1234")
	repTmpDir := filepath.Join(loc.Dir(), ".tmp-dir")
	stay := []string{
		filepath.Join(store.ChannelDir(dir, "ch"), ".tmp-root"),
		filepath.Join(filepath.Dir(loc.ASDir()), ".tmp-period"),
		filepath.Join(loc.ASDir(), ".tmp-as"),
		filepath.Join(repTmpDir, "inner"),
	}
	if err := os.WriteFile(repTmp, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(repTmpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range stay {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Retention does not matter to the sweep: every rebuild runs it.
	for _, r := range []Retention{{}, windowDeleting()} {
		if err := os.WriteFile(repTmp, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := RebuildFromDisk(NewChannelIndex(PublishImmediately, r), dir, "ch"); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(repTmp); !os.IsNotExist(err) {
			t.Errorf("temp file in the representation directory stayed: %v", err)
		}
		for _, p := range stay {
			if _, err := os.Stat(p); err != nil {
				t.Errorf("%s was removed: %v", p, err)
			}
		}
		for _, n := range span(1, 5) {
			if _, err := os.Stat(segPath(dir, n)); err != nil {
				t.Errorf("segment %d was touched: %v", n, err)
			}
		}
	}
}
