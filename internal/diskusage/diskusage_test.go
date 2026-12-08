package diskusage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/a840817a/sluice/internal/metrics"
)

// write creates the file path under root with n bytes in it.
func write(t *testing.T, root, path string, n int) {
	t.Helper()
	full := filepath.Join(root, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, make([]byte, n), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fixture is a data dir and a tracker over it in which the channels map says
// which IDs are configured.
type fixture struct {
	dir      string
	channels map[string]bool
	tracker  *Tracker
}

func newFixture(t *testing.T, channels ...string) *fixture {
	t.Helper()
	f := &fixture{dir: t.TempDir(), channels: map[string]bool{}}
	for _, id := range channels {
		f.channels[id] = true
	}
	f.tracker = New(f.dir, func() []string {
		var ids []string
		for id := range f.channels {
			ids = append(ids, id)
		}
		return ids
	}, func(id string) bool { return f.channels[id] }, func(string) (uint64, uint64, error) { return 40, 100, nil })
	return f
}

func (f *fixture) figures(t *testing.T, name string) Figures {
	t.Helper()
	got, ok := f.tracker.Figures(name)
	if !ok {
		t.Fatalf("no figures for %q", name)
	}
	return got
}

// A walk counts the length of every regular file under the directory: the
// exports/ directory's as Export, all the rest, whatever its name and however
// deep, as Data. A symlink is not followed.
func TestWalkSumsFileLengths(t *testing.T) {
	f := newFixture(t, "c")
	write(t, f.dir, "c/periods/0/video_0/v/1.m4s", 100)
	write(t, f.dir, "c/periods/0/video_0/v/.tmp-123", 7)
	write(t, f.dir, "c/.hidden", 3)
	write(t, f.dir, "c/.decrypt-staging/video_0/deep/seg", 11)
	write(t, f.dir, "c/exports.txt", 13)
	write(t, f.dir, "c/exports/a.mp4", 1000)
	write(t, f.dir, "c/exports/a.json", 5)
	write(t, f.dir, "c/exports/nested/z", 2)
	write(t, f.dir, "outside/big", 5000)
	if err := os.Symlink(filepath.Join(f.dir, "outside", "big"), filepath.Join(f.dir, "c", "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(f.dir, "outside"), filepath.Join(f.dir, "c", "dirlink")); err != nil {
		t.Fatal(err)
	}

	f.tracker.Walk("c")
	if got, want := f.figures(t, "c"), (Figures{Data: 100 + 7 + 3 + 11 + 13, Export: 1000 + 5 + 2}); got != want {
		t.Errorf("figures = %+v, want %+v", got, want)
	}
}

// A walk replaces the figures, so a file added behind the gateway's back is
// counted and one removed is not.
func TestWalkReplacesFigures(t *testing.T) {
	f := newFixture(t, "c")
	write(t, f.dir, "c/periods/a", 100)
	write(t, f.dir, "c/periods/b", 50)
	f.tracker.Walk("c")
	f.tracker.Meter("c").Gained(1000)

	write(t, f.dir, "c/periods/behind-our-back", 25)
	if err := os.Remove(filepath.Join(f.dir, "c/periods/b")); err != nil {
		t.Fatal(err)
	}
	f.tracker.Walk("c")
	if got, want := f.figures(t, "c").Data, int64(125); got != want {
		t.Errorf("Data = %d, want %d", got, want)
	}
}

// Between walks the figure follows the segments written and removed, and
// never goes below zero. Nothing is reported before a walk has finished.
func TestMeterMovesTheFigureBetweenWalks(t *testing.T) {
	f := newFixture(t, "c")
	m := f.tracker.Meter("c")
	m.Gained(10)
	if _, ok := f.tracker.Figures("c"); ok {
		t.Fatal("figures reported before the first walk")
	}
	f.tracker.Walk("c")
	if got := f.figures(t, "c"); got != (Figures{}) {
		t.Fatalf("a configured channel with no directory = %+v, want 0/0", got)
	}
	m.Gained(300)
	m.Gained(200)
	m.Lost(150)
	if got := f.figures(t, "c").Data; got != 350 {
		t.Errorf("Data = %d, want 350", got)
	}
	m.Lost(10000)
	if got := f.figures(t, "c").Data; got != 0 {
		t.Errorf("Data = %d after losing more than it held, want 0", got)
	}
}

// A directory that is not a configured channel's is a leftover, and a
// channel's own is not; a directory that disappears drops out, and a
// configured channel without one holds 0/0.
func TestReportSeparatesLeftoversFromChannels(t *testing.T) {
	f := newFixture(t, "c", "nodir")
	write(t, f.dir, "c/periods/x", 100)
	write(t, f.dir, "zz-old/periods/x", 40)
	write(t, f.dir, "aa-old/exports/e.mp4", 60)
	write(t, f.dir, "channels.json", 999) // a file, not a directory
	f.tracker.WalkAll()

	rep := f.tracker.Report()
	want := []Leftover{
		{Name: "aa-old", Figures: Figures{Export: 60}},
		{Name: "zz-old", Figures: Figures{Data: 40}},
	}
	if len(rep.Leftovers) != len(want) || rep.Leftovers[0] != want[0] || rep.Leftovers[1] != want[1] {
		t.Errorf("leftovers = %+v, want %+v", rep.Leftovers, want)
	}
	if rep.Used != 200 {
		t.Errorf("used = %d, want 200", rep.Used)
	}
	if rep.Free == nil || *rep.Free != 40 || rep.Total == nil || *rep.Total != 100 {
		t.Errorf("space = %v/%v, want 40/100", rep.Free, rep.Total)
	}
	if got := f.figures(t, "nodir"); got != (Figures{}) {
		t.Errorf("channel without a directory = %+v, want 0/0", got)
	}

	if err := os.RemoveAll(filepath.Join(f.dir, "zz-old")); err != nil {
		t.Fatal(err)
	}
	f.tracker.WalkAll()
	if rep := f.tracker.Report(); len(rep.Leftovers) != 1 || rep.Leftovers[0].Name != "aa-old" || rep.Used != 160 {
		t.Errorf("after a directory vanished: %+v", rep)
	}
}

// With nothing left over the leftovers are an empty list, not nil, and an
// unknown space is not reported.
func TestReportWithNoLeftoversAndUnknownSpace(t *testing.T) {
	f := newFixture(t, "c")
	f.tracker.SetSpace(func(string) (uint64, uint64, error) { return 0, 0, errors.New("unsupported") })
	f.tracker.WalkAll()
	rep := f.tracker.Report()
	if rep.Leftovers == nil || len(rep.Leftovers) != 0 {
		t.Errorf("leftovers = %#v, want an empty non-nil list", rep.Leftovers)
	}
	if rep.Free != nil || rep.Total != nil {
		t.Errorf("space = %v/%v, want unknown", rep.Free, rep.Total)
	}
}

// A channel that is deleted with its Exports kept is measured as the
// leftover it now is, holding only the Exports.
func TestDeletedChannelBecomesALeftoverOfItsExports(t *testing.T) {
	f := newFixture(t, "c")
	write(t, f.dir, "c/periods/x", 100)
	write(t, f.dir, "c/exports/e.mp4", 60)
	f.tracker.WalkAll()

	delete(f.channels, "c")
	if err := os.RemoveAll(filepath.Join(f.dir, "c", "periods")); err != nil {
		t.Fatal(err)
	}
	f.tracker.ChannelDeleted("c")
	f.tracker.Walk("c")
	rep := f.tracker.Report()
	if len(rep.Leftovers) != 1 || rep.Leftovers[0] != (Leftover{Name: "c", Figures: Figures{Export: 60}}) {
		t.Errorf("leftovers = %+v, want only the 60 export bytes of c", rep.Leftovers)
	}
}

// gauge reads a gauge through the default registry.
func gauge(t *testing.T, g prometheus.Gauge) float64 {
	t.Helper()
	var m dto.Metric
	if err := g.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetGauge().GetValue()
}

func series(t *testing.T, channel string) int {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, fam := range families {
		if fam.GetName() != "mpd_channel_disk_bytes" {
			continue
		}
		for _, m := range fam.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "channel" && l.GetValue() == channel {
					n++
				}
			}
		}
	}
	return n
}

// A configured channel has a data and an exports series once walked, they
// follow the segments, and they go when the channel is deleted. A directory
// that is no channel's has none.
func TestChannelGaugesFollowTheChannel(t *testing.T) {
	f := newFixture(t, "gauge-c")
	write(t, f.dir, "gauge-c/periods/x", 100)
	write(t, f.dir, "gauge-c/exports/e", 60)
	write(t, f.dir, "gauge-left/x", 5)
	if got := series(t, "gauge-c"); got != 0 {
		t.Fatalf("%d series before any walk", got)
	}
	f.tracker.WalkAll()
	if got := series(t, "gauge-c"); got != 2 {
		t.Fatalf("%d series for a walked channel, want 2", got)
	}
	if got := gauge(t, metrics.ChannelDiskBytes.WithLabelValues("gauge-c", "data")); got != 100 {
		t.Errorf("data gauge = %v, want 100", got)
	}
	if got := gauge(t, metrics.ChannelDiskBytes.WithLabelValues("gauge-c", "exports")); got != 60 {
		t.Errorf("exports gauge = %v, want 60", got)
	}
	if got := series(t, "gauge-left"); got != 0 {
		t.Errorf("a leftover has %d series", got)
	}

	f.tracker.Meter("gauge-c").Gained(11)
	if got := gauge(t, metrics.ChannelDiskBytes.WithLabelValues("gauge-c", "data")); got != 111 {
		t.Errorf("data gauge after a segment = %v, want 111", got)
	}

	delete(f.channels, "gauge-c")
	f.tracker.ChannelDeleted("gauge-c")
	if got := series(t, "gauge-c"); got != 0 {
		t.Errorf("%d series left after the channel was deleted", got)
	}
	f.tracker.Walk("gauge-c")
	if got := series(t, "gauge-c"); got != 0 {
		t.Errorf("a walk of the deleted channel's leftover brought back %d series", got)
	}
}

// The filesystem gauges follow the space after a walk, and keep their value
// when the space is unknown.
func TestSpaceGauges(t *testing.T) {
	f := newFixture(t)
	f.tracker.WalkAll()
	if got := gauge(t, metrics.DataDirFreeBytes); got != 40 {
		t.Errorf("free gauge = %v, want 40", got)
	}
	if got := gauge(t, metrics.DataDirTotalBytes); got != 100 {
		t.Errorf("total gauge = %v, want 100", got)
	}
	f.tracker.SetSpace(func(string) (uint64, uint64, error) { return 0, 0, errors.New("unsupported") })
	f.tracker.WalkAll()
	if got := gauge(t, metrics.DataDirFreeBytes); got != 40 {
		t.Errorf("free gauge = %v after an unknown space, want it left at 40", got)
	}
}

// RefreshSpace hands the listener each reading, a failed one with its error,
// and a walk's own reading reaches it too.
func TestRefreshSpaceTellsTheListener(t *testing.T) {
	f := newFixture(t)
	type reading struct {
		free, total uint64
		err         error
	}
	var got []reading
	f.tracker.SetOnSpace(func(free, total uint64, err error) { got = append(got, reading{free, total, err}) })

	f.tracker.RefreshSpace()
	unsupported := errors.New("unsupported")
	f.tracker.SetSpace(func(string) (uint64, uint64, error) { return 0, 0, unsupported })
	f.tracker.RefreshSpace()
	f.tracker.SetSpace(func(string) (uint64, uint64, error) { return 7, 100, nil })
	f.tracker.WalkAll()

	want := []reading{{40, 100, nil}, {0, 0, unsupported}, {7, 100, nil}}
	if len(got) != len(want) {
		t.Fatalf("listener heard %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("reading %d = %v, want %v", i, got[i], want[i])
		}
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("never happened: %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// The goroutine walks once at start, and walks a directory it is asked to;
// asks that arrive together are served and the figures replaced.
func TestStartWalksAtStartAndOnRequest(t *testing.T) {
	f := newFixture(t, "c")
	write(t, f.dir, "c/periods/x", 100)
	f.tracker.Start(t.Context())
	t.Cleanup(f.tracker.Stop)
	eventually(t, "the first walk", func() bool { _, ok := f.tracker.Figures("c"); return ok })
	if got := f.figures(t, "c").Data; got != 100 {
		t.Fatalf("Data = %d after the first walk, want 100", got)
	}

	write(t, f.dir, "c/periods/y", 20)
	f.tracker.Request("c")
	f.tracker.Request("c")
	eventually(t, "the requested walk", func() bool { return f.figures(t, "c").Data == 120 })

	write(t, f.dir, "late/z", 9)
	f.tracker.Request("late")
	eventually(t, "a walk of a directory nothing knew", func() bool {
		_, ok := f.tracker.Figures("late")
		return ok
	})
}

func tracking() bool {
	buf := make([]byte, 1<<20)
	return strings.Contains(string(buf[:runtime.Stack(buf, true)]), "diskusage.(*Tracker).run")
}

// Stop ends the goroutine and waits for it, and so does the end of the context
// it was started with.
func TestStopLeavesNoGoroutine(t *testing.T) {
	f := newFixture(t, "c")
	f.tracker.Start(t.Context())
	f.tracker.Stop()
	if tracking() {
		t.Error("the goroutine still runs after Stop")
	}

	g := newFixture(t, "c")
	ctx, cancel := context.WithCancel(t.Context())
	g.tracker.Start(ctx)
	cancel()
	g.tracker.Stop()
	if tracking() {
		t.Error("the goroutine still runs after its context ended and Stop")
	}
	g.tracker.Stop() // twice is fine
}

// endsAfter is a context that ends once Err has been asked left times, which
// puts the end in the middle of a walk.
type endsAfter struct {
	context.Context
	left *int
}

func (c endsAfter) Err() error {
	if *c.left > 0 {
		*c.left--
		return nil
	}
	return context.Canceled
}

// A walk its context ends partway is abandoned: half a sum is not a
// measurement, so a directory measured before keeps its figures and one never
// measured stays unmeasured.
func TestAbandonedWalkKeepsTheFigures(t *testing.T) {
	f := newFixture(t, "c", "new")
	write(t, f.dir, "c/periods/x", 100)
	write(t, f.dir, "new/periods/x", 7)
	f.tracker.Walk("c")
	write(t, f.dir, "c/periods/y", 20)

	for _, name := range []string{"c", "new"} {
		left := 2 // the directory itself and one entry under it
		if f.tracker.walk(endsAfter{t.Context(), &left}, name) {
			t.Errorf("walk(%q) reported a measurement though its context ended", name)
		}
	}
	if got := f.figures(t, "c").Data; got != 100 {
		t.Errorf("Data = %d after an abandoned walk, want the 100 measured before", got)
	}
	if got, ok := f.tracker.Figures("new"); ok {
		t.Errorf("an abandoned first walk left figures %+v, want none", got)
	}

	f.tracker.Walk("c")
	if got := f.figures(t, "c").Data; got != 120 {
		t.Errorf("Data = %d after a full walk, want 120", got)
	}
}

// The filesystem gauges do not wait for a walk: they are refreshed while the
// walking goroutine is held up.
func TestSpaceGaugesDoNotWaitForAWalk(t *testing.T) {
	f := newFixture(t, "c")
	f.tracker.spaceEvery = time.Millisecond
	f.tracker.SetSpace(func(string) (uint64, uint64, error) { return 41, 100, nil })
	walking, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.tracker.configured = func() []string {
		once.Do(func() { close(walking) })
		<-release
		return nil
	}
	f.tracker.Start(t.Context())
	t.Cleanup(f.tracker.Stop)
	t.Cleanup(func() { close(release) })

	<-walking
	eventually(t, "the first reading", func() bool { return gauge(t, metrics.DataDirFreeBytes) == 41 })
	f.tracker.SetSpace(func(string) (uint64, uint64, error) { return 5, 100, nil })
	eventually(t, "a reading taken while the walk is held up", func() bool {
		return gauge(t, metrics.DataDirFreeBytes) == 5
	})
}

// A segment's bytes move the figure and the gauge without asking whether the
// directory is a channel's: the last walk settled that, and the question
// would make every stored segment wait on the channel store.
func TestMeterDoesNotAskTheChannelStore(t *testing.T) {
	f := newFixture(t, "ask-c")
	write(t, f.dir, "ask-c/periods/x", 100)
	asked := 0
	isChannel := f.tracker.isChannel
	f.tracker.isChannel = func(id string) bool { asked++; return isChannel(id) }
	f.tracker.Walk("ask-c")

	before := asked
	f.tracker.Meter("ask-c").Gained(11)
	f.tracker.Meter("ask-c").Lost(1)
	if asked != before {
		t.Errorf("the channel store was asked %d times for two segments, want 0", asked-before)
	}
	if got := gauge(t, metrics.ChannelDiskBytes.WithLabelValues("ask-c", "data")); got != 110 {
		t.Errorf("data gauge = %v, want 110", got)
	}
}

// A segment stored after its channel was deleted, by a pipeline still
// winding down, does not bring the channel's series back.
func TestLateSegmentDoesNotBringBackADeletedChannelsSeries(t *testing.T) {
	f := newFixture(t, "late-c")
	write(t, f.dir, "late-c/periods/x", 100)
	f.tracker.Walk("late-c")
	if got := series(t, "late-c"); got != 2 {
		t.Fatalf("%d series for a walked channel, want 2", got)
	}

	delete(f.channels, "late-c")
	f.tracker.ChannelDeleted("late-c")
	f.tracker.Meter("late-c").Gained(5)
	if got := series(t, "late-c"); got != 0 {
		t.Errorf("a segment stored after the channel was deleted brought back %d series", got)
	}
}
