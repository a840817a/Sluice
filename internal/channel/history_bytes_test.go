package channel

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/diskusage"
	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/store"
)

// countingUsage is the real tracker, counting the walks asked for.
type countingUsage struct {
	t        *diskusage.Tracker
	mu       sync.Mutex
	requests int
}

func (c *countingUsage) Measured(name string) (diskusage.Measured, bool) { return c.t.Measured(name) }

func (c *countingUsage) Request(name string) {
	c.mu.Lock()
	c.requests++
	c.mu.Unlock()
	c.t.Request(name)
}

func (c *countingUsage) asked() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.requests
}

// ingestTrim stores segments from..to of every dashTrimRep in p0 of ch as
// the processor does: the file, the commit, and the bytes gained.
func ingestTrim(t *testing.T, m *Manager, rt *channelRuntime, dataDir string, from, to uint64) {
	t.Helper()
	meter := m.usage.Meter("ch")
	for _, r := range dashTrimReps {
		loc := r.loc(dataDir, "ch", "p0")
		ticks := int64(2 * float64(r.scale))
		for n := from; n <= to; n++ {
			path := loc.SegmentPath(n, r.ext)
			if err := os.WriteFile(path, bytes.Repeat([]byte{0x47}, r.size), 0o644); err != nil {
				t.Fatal(err)
			}
			rt.liveIndex.Commit(index.RepRef{PeriodID: "p0", ASID: r.asID, RepID: r.repID, MediaType: r.media},
				index.SegmentState{SegNo: n, Path: path, StartPTS: int64(n) * ticks, EndPTS: int64(n+1) * ticks, Timescale: r.scale})
			meter.Gained(int64(r.size))
		}
	}
}

// startAtTheLimit starts the 300-segment fixture under a 200000-byte limit,
// walks it once and cuts it to the limit, counting the walks asked for from
// then on.
func startAtTheLimit(t *testing.T) (*Manager, *channelRuntime, *countingUsage, string) {
	t.Helper()
	const limit = 200000
	gw := trimGateway(t)
	m, rt := startDASHFixture(t, gw, limitedDASH("", strconv.Itoa(limit)+"B"), 300)
	usage := &countingUsage{t: m.usage}
	rt.trimmer.usage = usage
	m.usage.Walk("ch")
	mustPass(t, rt)
	if rt.trimmer.counters().files == 0 {
		t.Fatal("the byte rule deleted nothing")
	}
	if got := mediaBytes(t, m); got > limit {
		t.Fatalf("figure after the first cut %d, over %d", got, limit)
	}
	return m, rt, usage, gw.Store.DataDir
}

// Two passes in a row at the byte limit converge: the figure the walk set,
// moved by what the first pass reported lost and what was stored since, is
// exact, so the second pass deletes just what was ingested in between, one
// position of the three tracks per position stored.
func TestHistoryByteRulePassesInARowConverge(t *testing.T) {
	m, rt, _, dir := startAtTheLimit(t)
	first := rt.trimmer.counters().files
	firstKept := heldNumbers(rt, "p0", "0", "v0")[0]
	ingestTrim(t, m, rt, dir, 300, 309)
	mustPass(t, rt)
	if got := rt.trimmer.counters().files - first; got != 3*10 {
		t.Errorf("the second pass deleted %d files, want 30: the 10 positions stored since", got)
	}
	assertHeld(t, rt, dir, span(firstKept+10, 309))
	if got := mediaBytes(t, m); got > 200000 {
		t.Errorf("figure after the second pass %d, over the limit", got)
	}
}

// A channel that sits at its byte limit, storing a little before every pass,
// asks for no walk when nothing overlapped the one it has.
func TestHistoryByteRuleAtTheLimitAsksNoWalk(t *testing.T) {
	m, rt, usage, dir := startAtTheLimit(t)
	next := uint64(300)
	for range 10 {
		before := rt.trimmer.counters().files
		ingestTrim(t, m, rt, dir, next, next+4)
		next += 5
		mustPass(t, rt)
		if got := rt.trimmer.counters().files - before; got != 3*5 {
			t.Errorf("a pass at the limit deleted %d files, want 15", got)
		}
	}
	if got := usage.asked(); got != 0 {
		t.Errorf("%d walks asked for over 11 passes at the limit, want 0", got)
	}
}

// A walk that counted files the restart then removed without a loss
// report (the rebuild's sweep of temp files) is not used by the restarted
// trimmer: the byte rule waits for a walk begun after the runtime started.
func TestHistoryByteRuleRestartWaitsForAWalkOfItsOwn(t *testing.T) {
	gw := trimGateway(t)
	dir := gw.Store.DataDir
	for _, r := range dashTrimReps {
		writeTrimSegments(t, dir, "ch", "p0", r, 0, 299, 2, trimBase.Add(-time.Hour))
	}
	probe := newTestManager(t, gw)
	probe.usage.Walk("ch")
	// Room for the origin MPD the accept saves.
	limit := mediaBytes(t, probe) + 8192
	killed := filepath.Join(dashTrimReps[0].loc(dir, "ch", "p0").Dir(), ".tmp-killed")
	if err := os.WriteFile(killed, make([]byte, 100_000), 0o644); err != nil {
		t.Fatal(err)
	}
	m := newTestManager(t, gw)
	t.Cleanup(m.StopAll)
	m.usage.Walk("ch")
	if got := mediaBytes(t, m); got <= limit {
		t.Fatalf("the walk found %d, want the temp file counted and over %d", got, limit)
	}
	rt := trimTestChannel(t, m, "ch", limitedDASH("", strconv.FormatInt(limit, 10)+"B"))
	acceptMPD(t, rt, "p0")
	t.Cleanup(protectedFiles(t, dir, "ch", "p0"))
	if _, err := os.Stat(killed); !os.IsNotExist(err) {
		t.Fatalf("the rebuild left the temp file: %v", err)
	}
	mustPass(t, rt)
	assertHeld(t, rt, dir, span(0, 299))
	m.usage.Walk("ch")
	mustPass(t, rt)
	assertHeld(t, rt, dir, span(0, 299))
}

// A figure the tracker calls Overlapped is never acted on: the trimmer asks
// for one walk, again only when a newer figure is overlapped too, and cuts
// once a figure is clean. This is the trimmer a restart builds while the
// tracker, which outlives runtimes, still holds a walk a deletion
// overlapped.
func TestHistoryByteRuleWaitsOutAnOverlappedFigure(t *testing.T) {
	gw := trimGateway(t)
	_, rt := startDASHFixture(t, gw, limitedDASH("", "1000000B"), 300)
	fake := &fakeUsage{walked: true}
	fake.m.Data = 10_000_000
	fake.m.WalkStart = time.Now().Add(-time.Minute)
	fake.m.Overlapped = true
	rebuildTrimmer(t, rt, fake)

	mustPass(t, rt)
	mustPass(t, rt)
	assertHeld(t, rt, gw.Store.DataDir, span(0, 299))
	if fake.requests != 1 {
		t.Errorf("%d walks asked for, want 1", fake.requests)
	}
	fake.m.WalkStart = time.Now()
	mustPass(t, rt)
	assertHeld(t, rt, gw.Store.DataDir, span(0, 299))
	if fake.requests != 2 {
		t.Errorf("%d walks asked for after a newer overlapped figure, want 2", fake.requests)
	}
	fake.m.Overlapped = false
	mustPass(t, rt)
	if rt.trimmer.counters().files == 0 {
		t.Error("a clean figure was not used")
	}
	if fake.requests != 2 {
		t.Errorf("%d walks asked for after a deleting pass on a clean figure, want 2", fake.requests)
	}
}

// rebuildTrimmer makes rt's trimmer read usage, as newHistoryTrimmer
// leaves a new one: it has asked for a walk and holds nothing else.
func rebuildTrimmer(t *testing.T, rt *channelRuntime, usage historyUsage) {
	t.Helper()
	h := rt.trimmer
	h.usage = usage
	h.walkAsked, h.askedOver = false, time.Time{}
	if h.hist.MaxBytesValue > 0 {
		h.askWalk()
	}
}

// A pass whose context ends while it plans returns without deleting, and
// without waiting for the rest of the plan.
func TestHistoryPassStopsPlanningWhenItsContextEnds(t *testing.T) {
	gw := trimGateway(t)
	_, rt := startDASHFixture(t, gw, limitedDASH("200s", ""), 300)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lstat := rt.trimmer.lstat
	rt.trimmer.lstat = func(p string) (os.FileInfo, error) {
		cancel()
		return lstat(p)
	}
	// A step would run whatever the context says.
	rt.trimmer.exclusive = func(_ context.Context, fn func() error) error { return fn() }
	if err := rt.trimmer.pass(ctx); err == nil {
		t.Error("a pass whose context ended returned no error")
	}
	assertHeld(t, rt, gw.Store.DataDir, span(0, 299))
}

// A period removed whole reports the temp files it removes as lost, so a
// walk that counted them leaves no figure too large behind.
func TestHistoryWholePeriodReportsItsTempFilesLost(t *testing.T) {
	gw := trimGateway(t)
	gw.Window.Depth = 0
	dir := gw.Store.DataDir
	for _, r := range dashTrimReps {
		writeTrimSegments(t, dir, "ch", "gone", r, 0, 9, 2, trimBase.Add(-3*time.Hour))
		writeTrimSegments(t, dir, "ch", "p0", r, 0, 99, 2, trimBase.Add(-time.Hour))
	}
	m := newTestManager(t, gw)
	t.Cleanup(m.StopAll)
	rt := trimTestChannel(t, m, "ch", limitedDASH("100s", ""))
	acceptMPD(t, rt, "p0")
	// After the rebuild, which sweeps temp files: a write in flight.
	tmp := filepath.Join(dashTrimReps[0].loc(dir, "ch", "gone").Dir(), ".tmp-inflight")
	if err := os.WriteFile(tmp, make([]byte, 777), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := recordLost(rt)
	mustPass(t, rt)
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatalf("the temp file of a period gone whole: %v", err)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if !slices.Contains(rec.sizes, 777) {
		t.Errorf("lost sizes %v lack the temp file's 777", rec.sizes)
	}
}

// staleListingRun writes period p0 (files 2 h old) and the current period
// p1 (1 h old), 100 segments of 2 s each, starts ch under cfg with the live
// window at 0, accepts an MPD listing periods and runs one pass (after a
// walk, for a byte limit made 40 positions short of the media). It returns
// what p0 and p1 hold of each Representation, failing if p1 lost its init.
func staleListingRun(t *testing.T, age string, bytesShort bool, periods ...string) (p0, p1 [][]uint64) {
	t.Helper()
	gw := trimGateway(t)
	gw.Window.Depth = 0
	dir := gw.Store.DataDir
	for _, r := range dashTrimReps {
		writeTrimSegments(t, dir, "ch", "p0", r, 0, 99, 2, trimBase.Add(-2*time.Hour))
		writeTrimSegments(t, dir, "ch", "p1", r, 0, 99, 2, trimBase.Add(-time.Hour))
	}
	limit := ""
	if bytesShort {
		probe := newTestManager(t, gw)
		probe.usage.Walk("ch")
		// Room for the origin MPD the accept saves.
		limit = strconv.FormatInt(mediaBytes(t, probe)+8192-40*1250, 10) + "B"
	}
	m := newTestManager(t, gw)
	defer m.StopAll()
	rt := trimTestChannel(t, m, "ch", limitedDASH(age, limit))
	acceptMPD(t, rt, periods...)
	m.usage.Walk("ch")
	mustPass(t, rt)
	for _, r := range dashTrimReps {
		p0 = append(p0, heldNumbers(rt, "p0", r.asID, r.repID))
		p1 = append(p1, heldNumbers(rt, "p1", r.asID, r.repID))
		loc := r.loc(dir, "ch", "p1")
		if r.ext != store.ExtVTT {
			if _, err := os.Stat(loc.InitPath()); err != nil {
				t.Errorf("listing %v: p1 %s lost its init: %v", periods, r.repID, err)
			}
		}
		if _, err := os.Stat(loc.SidecarPath()); err != nil {
			t.Errorf("listing %v: p1 %s lost its sidecar: %v", periods, r.repID, err)
		}
	}
	return p0, p1
}

// An MPD from a lagging edge that lists only the period before the current
// one does not make the current period "unlisted and oldest": its files are
// newer than the listed period's, so it loses nothing it would not lose
// listed, under the age rule and under the byte rule, and never goes whole.
func TestHistoryStaleListingKeepsTheCurrentPeriod(t *testing.T) {
	for _, rule := range []struct {
		name  string
		age   string
		bytes bool
	}{{"age", "150s", false}, {"bytes", "", true}} {
		t.Run(rule.name, func(t *testing.T) {
			_, listed := staleListingRun(t, rule.age, rule.bytes, "p0", "p1")
			_, stale := staleListingRun(t, rule.age, rule.bytes, "p0")
			for x, r := range dashTrimReps {
				if len(stale[x]) == 0 {
					t.Errorf("%s: the current period was emptied by a stale listing", r.repID)
					continue
				}
				if len(listed[x]) == 0 || stale[x][0] > listed[x][0] {
					t.Errorf("%s: p1 keeps %v under a stale listing, %v when listed", r.repID, short(stale[x]), short(listed[x]))
				}
			}
		})
	}
}

// Promoting a period never costs the listed periods more than the listing
// alone would: under the stale listing [p0] the age rule could not tell
// whether p1 is newer media or an old period with fresh files, so p0 keeps
// what it keeps as the newest listed period, its newest 150 s, rather than
// only its newest segment.
func TestHistoryPromotedPeriodCostsTheListedNothing(t *testing.T) {
	p0, _ := staleListingRun(t, "150s", false, "p0")
	for x, r := range dashTrimReps {
		if !slices.Equal(p0[x], span(25, 99)) {
			t.Errorf("p0 %s holds %v, want 25..99", r.repID, short(p0[x]))
		}
	}
}

// With both limits, an age pass that deletes inside every walk does not
// starve the byte rule: the walk takes off what was lost while it measured
// instead of being called untrustworthy, so the next pass cuts by bytes.
// The age pass runs inside each walk through the tracker's hook, with no
// sleeping and no race.
func TestHistoryAgeDeletionsInsideEveryWalkLeaveTheByteRuleRunning(t *testing.T) {
	gw := trimGateway(t)
	m, rt := startDASHFixture(t, gw, limitedDASH("400s", "150000B"), 300)
	dir := gw.Store.DataDir
	mustPass(t, rt) // the age rule alone: no walk yet
	assertHeld(t, rt, dir, span(100, 299))
	m.usage.SetBeforeMeasure(func(string) { mustPass(t, rt) })
	next := uint64(300)
	for cycle := range 3 {
		ingestTrim(t, m, rt, dir, next, next+19)
		next += 20
		m.usage.Walk("ch") // an age pass deletes 20 positions inside it
		if got, _ := m.usage.Measured("ch"); got.Overlapped {
			t.Fatalf("cycle %d: the walk an age pass overlapped is untrusted", cycle)
		}
		mustPass(t, rt)
		ageOnly := next - 200
		if first := heldNumbers(rt, "p0", "0", "v0")[0]; first <= ageOnly {
			t.Errorf("cycle %d: v0 starts at %d, the age rule's cut (%d): the byte rule did not run", cycle, first, ageOnly)
		}
	}
	// Each walk missed the files its age pass deleted first, so its figure
	// was low by up to 20 positions (keeps more); a walk nothing overlaps
	// and one pass bring the store to the limit.
	m.usage.SetBeforeMeasure(nil)
	m.usage.Walk("ch")
	if got := mediaBytes(t, m); got > 150000+20*1250 {
		t.Errorf("a clean walk after the cycles finds %d, over the limit by more than the last walk's deletions", got)
	}
	mustPass(t, rt)
	m.usage.Walk("ch")
	if got := mediaBytes(t, m); got > 150000 {
		t.Errorf("after a pass on a clean walk %d, over the limit", got)
	}
}

// A Representation whose held segments carry no duration (a text track of
// a DASH template that omits @timescale records Timescale 0) cannot be
// aged: it keeps everything, and the trimmer says so once per runtime.
func TestHistoryUntimedRepresentationWarnsOnce(t *testing.T) {
	var logs lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	gw := trimGateway(t)
	dir := gw.Store.DataDir
	// t0 has no timescale (untimed); a0 has one but every segment starts
	// and ends at 0, as fMP4 from a template without @timescale does
	// until a restart rebuilds it.
	untimed := trimRepFixture{index.MediaText, "2", "t0", store.ExtVTT, 0, 50}
	writeTrimSegments(t, dir, "ch", "p0", dashTrimReps[0], 0, 299, 2, trimBase.Add(-time.Hour))
	writeTrimSegments(t, dir, "ch", "p0", dashTrimReps[1], 0, 299, 0, trimBase.Add(-time.Hour))
	writeTrimSegments(t, dir, "ch", "p0", untimed, 0, 299, 2, trimBase.Add(-time.Hour))
	m := newTestManager(t, gw)
	t.Cleanup(m.StopAll)
	rt := trimTestChannel(t, m, "ch", limitedDASH("200s", ""))
	acceptMPD(t, rt, "p0")
	mustPass(t, rt)
	mustPass(t, rt)
	if got := heldNumbers(rt, "p0", "0", "v0"); !slices.Equal(got, span(200, 299)) {
		t.Errorf("v0 holds %v, want 200..299", short(got))
	}
	for _, rep := range []struct{ as, id string }{{"1", "a0"}, {"2", "t0"}} {
		if got := heldNumbers(rt, "p0", rep.as, rep.id); !slices.Equal(got, span(0, 299)) {
			t.Errorf("%s holds %v, want all of 0..299", rep.id, short(got))
		}
	}
	out := logs.String()
	if got := warnedReps(out, "has no segment durations"); !slices.Equal(got, []string{"a0", "t0"}) {
		t.Errorf("untimed warnings name %v, want a0 and t0 once each:\n%s", got, out)
	}
	if got := warnedReps(out, "is ahead of the reference"); len(got) > 0 {
		t.Errorf("held-back warnings name %v, want none:\n%s", got, out)
	}
}

// warnedReps is the rep= value of each log line that contains msg, sorted.
func warnedReps(out, msg string) []string {
	var reps []string
	for line := range strings.Lines(out) {
		if !strings.Contains(line, msg) {
			continue
		}
		for field := range strings.FieldsSeq(line) {
			if rep, ok := strings.CutPrefix(field, "rep="); ok {
				reps = append(reps, rep)
			}
		}
	}
	slices.Sort(reps)
	return reps
}

// A rep whose timestamps run ahead of the reference's by more than the
// slack between two tracks' segment boundaries keeps segments past the age
// limit; the trimmer says so once per runtime, naming it. A well-behaved
// channel, one whose audio boundaries merely sit off the video's, one inside
// its mtime guard and one with nothing aged never warn.
func TestHistoryAheadRepresentationWarnsOnce(t *testing.T) {
	// shifted writes audio segments 0..to of dur seconds, their sidecar
	// timestamps shift seconds after the segment numbers' own.
	shifted := func(t *testing.T, dir string, to uint64, dur, shift float64, mtime time.Time) {
		r := dashTrimReps[1]
		loc := r.loc(dir, "ch", "p0")
		writeTrimSegments(t, dir, "ch", "p0", r, 0, to, dur, mtime)
		var sidecar []byte
		ticks := int64(dur * float64(r.scale))
		off := int64(shift * float64(r.scale))
		for n := uint64(0); n <= to; n++ {
			line, err := json.Marshal(store.SegmentMeta{SegNo: n, StartPTS: int64(n)*ticks + off,
				EndPTS: int64(n+1)*ticks + off, Timescale: r.scale})
			if err != nil {
				t.Fatal(err)
			}
			sidecar = append(append(sidecar, line...), '\n')
		}
		if err := os.WriteFile(loc.SidecarPath(), sidecar, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name  string
		age   string
		mtime time.Duration // before trimBase
		vDur  float64       // video segment seconds; 600 s of it
		aDur  float64       // audio segment seconds; 600 s of it
		shift float64       // audio timestamps' lead over the video's, s
		warn  []string
		held  string // the held_back the warning gives
	}{
		{"audio 10 h ahead", "200s", time.Hour, 2, 2, 36000, []string{"a0"}, "held_back=200"},
		{"audio 6 s ahead", "200s", time.Hour, 2, 2, 6, []string{"a0"}, "held_back=3"},
		{"well-behaved", "200s", time.Hour, 2, 2, 0, nil, ""},
		// One audio segment straddles the video's cut time: held back by
		// one, as on every ordinary pass of an ffmpeg stream.
		{"audio boundaries 20 ms off", "200s", time.Hour, 2, 2, 0.02, nil, ""},
		// Audio of 1 s against video of 4 s holds back three segments, all
		// of them before the video's next boundary.
		{"1 s audio against 4 s video", "201s", time.Hour, 4, 1, 0, nil, ""},
		// One audio segment of 6 s straddles it: held back by one, 6 s of
		// media against a video segment of 2 s.
		{"6 s audio against 2 s video", "198s", time.Hour, 2, 6, 1, nil, ""},
		{"ahead, inside the mtime guard", "200s", 100 * time.Second, 2, 2, 36000, nil, ""},
		{"ahead, nothing aged", "1000s", time.Hour, 2, 2, 36000, nil, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			var logs lockedBuffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })
			gw := trimGateway(t)
			dir := gw.Store.DataDir
			mtime := trimBase.Add(-c.mtime)
			writeTrimSegments(t, dir, "ch", "p0", dashTrimReps[0], 0, uint64(600/c.vDur)-1, c.vDur, mtime)
			shifted(t, dir, uint64(600/c.aDur)-1, c.aDur, c.shift, mtime)
			m := newTestManager(t, gw)
			t.Cleanup(m.StopAll)
			rt := trimTestChannel(t, m, "ch", limitedDASH(c.age, ""))
			acceptMPD(t, rt, "p0")
			for range 3 {
				mustPass(t, rt)
			}
			if c.shift == 36000 && c.warn != nil {
				if got := heldNumbers(rt, "p0", "1", "a0"); !slices.Equal(got, span(0, 299)) {
					t.Errorf("a0 holds %v, want all of 0..299", short(got))
				}
			}
			out := logs.String()
			if got := warnedReps(out, "is ahead of the reference track's timestamps"); !slices.Equal(got, c.warn) {
				t.Errorf("held-back warnings name %v, want %v:\n%s", got, c.warn, out)
			}
			if c.held != "" && strings.Count(out, c.held) != 1 {
				t.Errorf("the warning does not give %s once:\n%s", c.held, out)
			}
		})
	}
}
