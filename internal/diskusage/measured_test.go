package diskusage

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func (f *fixture) measured(t *testing.T, name string) Measured {
	t.Helper()
	got, ok := f.tracker.Measured(name)
	if !ok {
		t.Fatalf("no measurement for %q", name)
	}
	return got
}

// Staging counts exactly the bytes a walk found under the channel's
// decrypt staging directory, however deep, and nothing else; Data still
// includes them, so the figure the status shows is unchanged. A channel
// without one reports 0, and so does one whose staging-like names lie
// elsewhere. A segment written or removed after the walk moves Data, not
// Staging.
func TestWalkCountsStagingBytes(t *testing.T) {
	f := newFixture(t, "c", "plain")
	write(t, f.dir, "c/periods/0/video_0/v/1.m4s", 100)
	write(t, f.dir, "c/.decrypt-staging/p0/video_0.new/v/1.m4s", 11)
	write(t, f.dir, "c/.decrypt-staging/p0/video_0.old/v/1.m4s", 7)
	write(t, f.dir, "c/.decrypt-staging/p0/video_0.ready", 1)
	// Names that only look like it.
	write(t, f.dir, "c/periods/0/.decrypt-staging/1.m4s", 5)
	write(t, f.dir, "c/.decrypt-staging-old", 3)
	write(t, f.dir, "c/exports/.decrypt-staging/x", 2)
	write(t, f.dir, "plain/periods/0/video_0/v/1.m4s", 40)

	f.tracker.Walk("c")
	f.tracker.Walk("plain")
	c := f.measured(t, "c")
	if c.Staging != 11+7+1 {
		t.Errorf("Staging = %d, want 19", c.Staging)
	}
	if want := (Figures{Data: 100 + 11 + 7 + 1 + 5 + 3, Export: 2}); c.Figures != want {
		t.Errorf("figures = %+v, want %+v: staging stays in Data", c.Figures, want)
	}
	if got, _ := f.tracker.Figures("c"); got != c.Figures {
		t.Errorf("Figures() = %+v, differs from the measured figures %+v", got, c.Figures)
	}
	if p := f.measured(t, "plain"); p.Staging != 0 || p.Data != 40 {
		t.Errorf("a channel without staging: Staging %d, Data %d, want 0 and 40", p.Staging, p.Data)
	}

	f.tracker.Meter("c").Gained(1000)
	f.tracker.Meter("c").Lost(50)
	if got := f.measured(t, "c"); got.Staging != 19 || got.Data != c.Data+950 {
		t.Errorf("after a gain and a loss: Staging %d, Data %d, want 19 and %d", got.Staging, got.Data, c.Data+950)
	}

	// The staging directory going away is seen by the next walk.
	f.tracker.Walk("c")
	if err := removeAll(f.dir, "c/.decrypt-staging"); err != nil {
		t.Fatal(err)
	}
	f.tracker.Walk("c")
	if got := f.measured(t, "c"); got.Staging != 0 || got.Data != 100+5+3 {
		t.Errorf("staging gone: Staging %d, Data %d, want 0 and 108", got.Staging, got.Data)
	}
	if _, ok := f.tracker.Measured("never"); ok {
		t.Error("a directory never walked has a measurement")
	}
}

// WalkStart is read before the walk measures anything, so what changed
// before it is in the figure, and it moves forward with each walk.
func TestWalkStartPrecedesTheMeasurement(t *testing.T) {
	f := newFixture(t, "c")
	write(t, f.dir, "c/a", 10)

	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	reads := 0
	f.tracker.now = func() time.Time {
		reads++
		// A write that lands the instant the walk begins: a walk that read
		// the clock after measuring would not have counted it.
		if reads == 1 {
			write(t, f.dir, "c/during", 90)
		}
		return base.Add(time.Duration(reads) * time.Minute)
	}

	f.tracker.Walk("c")
	first := f.measured(t, "c")
	if first.WalkStart != base.Add(time.Minute) {
		t.Errorf("WalkStart = %v, want the clock's first reading", first.WalkStart)
	}
	if first.Data != 100 {
		t.Errorf("Data = %d, want 100: the file written as the walk began is counted, so the clock was read before measuring", first.Data)
	}

	f.tracker.Walk("c")
	second := f.measured(t, "c")
	if !second.WalkStart.After(first.WalkStart) || second.WalkStart != base.Add(2*time.Minute) {
		t.Errorf("second WalkStart = %v, want the next reading after %v", second.WalkStart, first.WalkStart)
	}
	if reads != 2 {
		t.Errorf("the clock was read %d times for two walks", reads)
	}
}

// With the real clock, a walk's start lies between the moments before it
// began and after it ended, and a later walk starts later.
func TestWalkStartIsTheWalksOwnTime(t *testing.T) {
	f := newFixture(t, "c")
	write(t, f.dir, "c/a", 1)
	before := time.Now()
	f.tracker.Walk("c")
	after := time.Now()
	first := f.measured(t, "c").WalkStart
	if first.Before(before) || first.After(after) {
		t.Errorf("WalkStart %v is outside [%v, %v]", first, before, after)
	}
	time.Sleep(2 * time.Millisecond)
	f.tracker.Walk("c")
	if second := f.measured(t, "c").WalkStart; !second.After(first) {
		t.Errorf("second WalkStart %v is not after the first %v", second, first)
	}
}

func removeAll(root, path string) error { return os.RemoveAll(filepath.Join(root, path)) }

// A walk is Overlapped when a loss was reported while it measured: it may
// have counted the file and then overwritten the decrement. A loss before
// it began, or after it stored its figure, leaves it clean (the latter is
// subtracted and keeps it exact), and the next clean walk clears the flag.
// A Request marks the figure Overlapped until a walk begun after it.
func TestWalkOverlappedByALoss(t *testing.T) {
	f := newFixture(t, "c")
	write(t, f.dir, "c/a", 100)
	write(t, f.dir, "c/b", 50)
	meter := f.tracker.Meter("c")

	f.tracker.Walk("c")
	if got := f.measured(t, "c"); got.Overlapped || got.Data != 150 {
		t.Fatalf("first walk %+v, want 150 and clean", got)
	}
	// After the walk stored its figure: subtracted, still clean.
	if err := removeAll(f.dir, "c/b"); err != nil {
		t.Fatal(err)
	}
	meter.Lost(50)
	if got := f.measured(t, "c"); got.Overlapped || got.Data != 100 {
		t.Errorf("after a later loss %+v, want 100 and clean", got)
	}

	// While the walk measures: the walk's clock reading stands for "during".
	write(t, f.dir, "c/b", 50)
	f.tracker.now = func() time.Time {
		meter.Lost(10)
		return time.Now()
	}
	f.tracker.Walk("c")
	if got := f.measured(t, "c"); !got.Overlapped {
		t.Errorf("a walk a loss overlapped: %+v, want Overlapped", got)
	}
	f.tracker.now = time.Now
	f.tracker.Walk("c")
	if got := f.measured(t, "c"); got.Overlapped || got.Data != 150 {
		t.Errorf("the next clean walk %+v, want 150 and clean", got)
	}

	f.tracker.Request("c")
	if got := f.measured(t, "c"); !got.Overlapped {
		t.Errorf("after a Request %+v, want Overlapped until a walk", got)
	}
	f.tracker.Walk("c")
	if got := f.measured(t, "c"); got.Overlapped {
		t.Errorf("a walk begun after the Request %+v, want clean", got)
	}
	// A Request while the walk measures overlaps it too.
	f.tracker.now = func() time.Time {
		f.tracker.Request("c")
		return time.Now()
	}
	f.tracker.Walk("c")
	if got := f.measured(t, "c"); !got.Overlapped {
		t.Errorf("a walk a Request overlapped: %+v, want Overlapped", got)
	}
	// A gain overlaps nothing: it can only make the figure too small.
	f.tracker.now = func() time.Time {
		meter.Gained(10)
		return time.Now()
	}
	f.tracker.Walk("c")
	if got := f.measured(t, "c"); got.Overlapped {
		t.Errorf("a walk a gain overlapped: %+v, want clean", got)
	}
}
