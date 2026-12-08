package httpapi

import (
	"os"
	"testing"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/store"
)

// The segments a refetch stores into a VOD are counted into the channel's
// disk figure as they are written, as ingest's are: with no walk in between,
// the figure has risen by their bytes.
func TestRefetchIntoVODCountsItsSegmentsOnDisk(t *testing.T) {
	o, release := rotatingStaticOrigin(t)
	release()
	f := newFixture(t)
	f.createChannel("c", cencChannelConfig(o, cencVideoKey, cencAudioKey))
	f.waitMode("c", ch.ModeVOD.String())

	disk := func() int64 {
		info, _ := f.mgr.Channel("c")
		if info.Status.Disk == nil {
			return -1
		}
		return info.Status.Disk.DataBytes
	}
	// The walk the transition asked for has finished once the figure is what
	// the directory holds; nothing asks for another.
	waitFor(t, "the walk of the VOD's directory", func() bool {
		return disk() == dirDataBytes(t, f.DataDir)
	})
	before := disk()

	addKeys(f, cencRotationKey)
	waitRefetchedIntoVOD(f, o)

	loc := store.RepLocation{DataDir: f.DataDir, ChannelID: "c", MediaType: "video", ASID: "0", RepID: cencReps[0].id}
	var want int64
	for _, n := range []uint64{3, 4} {
		fi, err := os.Stat(loc.SegmentPath(n, store.ExtFMP4))
		if err != nil {
			t.Fatalf("refetched segment %d: %v", n, err)
		}
		want += fi.Size()
	}
	if got := disk() - before; got != want {
		t.Errorf("the channel's disk figure rose by %d, want %d, the bytes of the refetched segments", got, want)
	}
}
