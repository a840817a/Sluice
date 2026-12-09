package channel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	gocfg "github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/diskusage"
	"github.com/a840817a/sluice/internal/index"
	imdp "github.com/a840817a/sluice/internal/mpd"
	"github.com/a840817a/sluice/internal/pipeline"
	"github.com/a840817a/sluice/internal/store"
)

// trimRepFixture is one Representation a trim test writes to disk.
type trimRepFixture struct {
	media, asID, repID, ext string
	scale                   uint32
	size                    int
}

// dashTrimReps are the video, audio and text Representations of a DASH
// channel, in the AdaptationSets the parser numbers them by position.
var dashTrimReps = []trimRepFixture{
	{index.MediaVideo, "0", "v0", store.ExtTS, 90000, 1000},
	{index.MediaAudio, "1", "a0", store.ExtTS, 48000, 200},
	{index.MediaText, "2", "t0", store.ExtVTT, 1000, 50},
}

// trimBase is the time trim tests run at; their segment files are an hour
// older unless a test says otherwise.
var trimBase = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

func (r trimRepFixture) loc(dataDir, id, period string) store.RepLocation {
	return store.RepLocation{DataDir: dataDir, ChannelID: id, PeriodID: period, MediaType: r.media, ASID: r.asID, RepID: r.repID}
}

// writeTrimSegments writes segments from..to of r in period, each segDur
// seconds long starting at number x segDur, with a sidecar record that times
// it, an init file, and mtime as each file's modification time.
func writeTrimSegments(t *testing.T, dataDir, id, period string, r trimRepFixture, from, to uint64, segDur float64, mtime time.Time) {
	t.Helper()
	loc := r.loc(dataDir, id, period)
	if err := os.MkdirAll(loc.Dir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(loc.InitPath(), []byte("init"), 0o644); err != nil {
		t.Fatal(err)
	}
	ticks := int64(segDur * float64(r.scale))
	// One write of the whole sidecar: appending a record at a time opens the
	// file each time, which is slow on macOS.
	var sidecar []byte
	for n := from; n <= to; n++ {
		path := loc.SegmentPath(n, r.ext)
		if err := os.WriteFile(path, bytes.Repeat([]byte{0x47}, r.size), 0o644); err != nil {
			t.Fatal(err)
		}
		line, err := json.Marshal(store.SegmentMeta{SegNo: n, StartPTS: int64(n) * ticks, EndPTS: int64(n+1) * ticks, Timescale: r.scale})
		if err != nil {
			t.Fatal(err)
		}
		sidecar = append(append(sidecar, line...), '\n')
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	f, err := os.OpenFile(loc.SidecarPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(sidecar); err != nil {
		t.Fatal(err)
	}
}

// trimGateway is a gateway config whose live window spans 60 s.
func trimGateway(t *testing.T) gocfg.Config {
	gw := configForTest(t)
	gw.Window = gocfg.WindowConfig{Depth: 60 * time.Second}
	return gw
}

func limitedDASH(age, bytes string) Config {
	return Config{SourceURL: "http://127.0.0.1:1/live.mpd", Enabled: true,
		History: "limited", HistoryMaxAge: age, HistoryMaxBytes: bytes}
}

// trimMPD is a dynamic MPD listing periods with the three dashTrimReps.
func trimMPD(t *testing.T, periods ...string) ([]byte, *imdp.ParsedMPD) {
	t.Helper()
	var b strings.Builder
	b.WriteString(`<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic" availabilityStartTime="2026-01-01T00:00:00Z" minimumUpdatePeriod="PT2S" timeShiftBufferDepth="PT60S">`)
	for _, p := range periods {
		fmt.Fprintf(&b, `<Period id="%s" start="PT0S">`, p)
		b.WriteString(`<AdaptationSet mimeType="video/mp4" contentType="video"><SegmentTemplate timescale="90000" duration="180000" media="v$Number$.m4s" initialization="vi.mp4" startNumber="0"/><Representation id="v0" bandwidth="1000000" codecs="avc1.4d401f" width="1280" height="720"/></AdaptationSet>`)
		b.WriteString(`<AdaptationSet mimeType="audio/mp4" contentType="audio" lang="en"><SegmentTemplate timescale="48000" duration="96000" media="a$Number$.m4s" initialization="ai.mp4" startNumber="0"/><Representation id="a0" bandwidth="128000" codecs="mp4a.40.2"/></AdaptationSet>`)
		b.WriteString(`<AdaptationSet mimeType="text/vtt" contentType="text" lang="en"><SegmentTemplate timescale="1000" duration="2000" media="t$Number$.vtt" startNumber="0"/><Representation id="t0" bandwidth="1000"/></AdaptationSet>`)
		b.WriteString(`</Period>`)
	}
	b.WriteString(`</MPD>`)
	raw := []byte(b.String())
	parsed, err := imdp.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return raw, parsed
}

// acceptMPD makes rt's DASH description accept an MPD listing periods, as
// its watcher does on a poll.
func acceptMPD(t *testing.T, rt *channelRuntime, periods ...string) {
	t.Helper()
	raw, parsed := trimMPD(t, periods...)
	rt.watcher.Description().Accept(raw, parsed, nil, trimBase)
}

// trimTestChannel starts channel id under gw and cfg over what is on disk,
// with the trimmer's clock at trimBase.
func trimTestChannel(t *testing.T, m *Manager, id string, cfg Config) *channelRuntime {
	t.Helper()
	rt, err := m.startForTest(context.Background(), id, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if rt.trimmer == nil {
		t.Fatal("a live limited channel has no trimmer")
	}
	rt.trimmer.now = func() time.Time { return trimBase }
	// The index lets a segment go before its file goes (I1): no file the
	// trimmer deletes is still held.
	remove := rt.trimmer.removeFiles
	rt.trimmer.removeFiles = func(paths []string, lost func(int64)) {
		held := make(map[string]bool)
		rt.liveIndex.ForEachRep(func(_ index.RepRef, rep *index.RepresentationState) {
			for _, s := range rep.Held() {
				held[s.Path] = true
			}
		})
		for _, p := range paths {
			if held[p] {
				t.Errorf("deleting %s, which the index still holds", p)
			}
		}
		remove(paths, lost)
	}
	return rt
}

// heldNumbers is what the live index holds of a Representation.
func heldNumbers(rt *channelRuntime, period, asID, repID string) []uint64 {
	rep := rt.liveIndex.FindRep(period, asID, repID)
	if rep == nil {
		return nil
	}
	var out []uint64
	for _, s := range rep.Held() {
		out = append(out, s.SegNo)
	}
	return out
}

// onDisk is the segment numbers in a Representation's directory.
func onDisk(t *testing.T, loc store.RepLocation) []uint64 {
	t.Helper()
	files, err := store.RepFiles(loc.Dir())
	if err != nil {
		t.Fatal(err)
	}
	return slices.Sorted(maps.Keys(files))
}

func span(from, to uint64) []uint64 {
	var out []uint64
	for n := from; n <= to; n++ {
		out = append(out, n)
	}
	return out
}

// protectedFiles plants every file a trim must never touch in channel id's
// directory and returns what checks them: each still there, byte for byte,
// except an origin.mpd, which only has to be there.
func protectedFiles(t *testing.T, dataDir, id string, periods ...string) (check func()) {
	t.Helper()
	ch := store.ChannelDir(dataDir, id)
	files := map[string][]byte{
		filepath.Join(ch, "keys.json"):                  []byte(`{"keys":"k"}`),
		filepath.Join(ch, store.OriginMPDFileName):      []byte("<MPD/>"),
		filepath.Join(ch, "hls-source.json"):            []byte(`{"variants":[]}`),
		filepath.Join(ch, "exports", "e1", "out.mp4"):   []byte("export"),
		filepath.Join(ch, "exports", "e1", "meta.json"): []byte(`{}`),
	}
	for _, p := range periods {
		files[store.PeriodOriginMPDPath(dataDir, id, p)] = []byte("<MPD period/>")
		files[filepath.Join(dashTrimReps[0].loc(dataDir, id, p).ASDir(), "decrypt.json")] = []byte(`{"withheld":[]}`)
	}
	for path, data := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return func() {
		t.Helper()
		for path, want := range files {
			got, err := os.ReadFile(path)
			// A running watcher may rewrite an origin.mpd it accepts; the
			// trimmer must only leave it in place.
			if filepath.Base(path) == store.OriginMPDFileName && err == nil && len(got) > 0 {
				continue
			}
			if err != nil || !bytes.Equal(got, want) {
				t.Errorf("protected file %s: %q, %v; want %q", path, got, err, want)
			}
		}
	}
}

// lostRecorder counts what a usage meter is told was lost.
type lostRecorder struct {
	mu    sync.Mutex
	sizes []int64
}

func (l *lostRecorder) lost(n int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sizes = append(l.sizes, n)
}

func (l *lostRecorder) total() (files int, bytes int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, n := range l.sizes {
		bytes += n
	}
	return len(l.sizes), bytes
}

// recordLost makes rt's trimmer tell rec what it loses, and the meter too.
func recordLost(rt *channelRuntime) *lostRecorder {
	rec := &lostRecorder{}
	meter := rt.trimmer.lost
	rt.trimmer.lost = func(n int64) { rec.lost(n); meter(n) }
	return rec
}

func mustPass(t *testing.T, rt *channelRuntime) {
	t.Helper()
	if err := rt.trimmer.pass(context.Background()); err != nil {
		t.Fatalf("pass: %v", err)
	}
}

var playlistSegment = regexp.MustCompile(`(?m)^[^#].*?/(\d+)\.(?:m4s|ts|vtt)(?:\?.*)?$`)

// playlistNumbers is the segment numbers an HLS media playlist lists.
func playlistNumbers(t *testing.T, playlist []byte) []uint64 {
	t.Helper()
	var out []uint64
	for _, m := range playlistSegment.FindAllSubmatch(playlist, -1) {
		n, err := strconv.ParseUint(string(m[1]), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

// One age pass over a DASH channel's video, audio and text, 300 segments of
// 2 s each, keeps exactly the newest 200 s of each: 200..299. Video and audio
// then start at the same time, the DASH manifest and the HLS playlists list
// exactly what is kept, each listed segment is a file, the deleted files are
// gone and were each reported lost, and the status counts them.
func TestHistoryAgePassKeepsExactlyTheNewestMaxAge(t *testing.T) {
	gw := trimGateway(t)
	dir := gw.Store.DataDir
	for _, r := range dashTrimReps {
		writeTrimSegments(t, dir, "ch", "p0", r, 0, 299, 2, trimBase.Add(-time.Hour))
	}
	m := newTestManager(t, gw)
	t.Cleanup(m.StopAll)
	rt := trimTestChannel(t, m, "ch", limitedDASH("200s", ""))
	rec := recordLost(rt)
	acceptMPD(t, rt, "p0")
	check := protectedFiles(t, dir, "ch", "p0")

	mustPass(t, rt)

	var wantFiles int
	var wantBytes int64
	for _, r := range dashTrimReps {
		if got := heldNumbers(rt, "p0", r.asID, r.repID); !slices.Equal(got, span(200, 299)) {
			t.Errorf("%s holds %v, want 200..299", r.repID, got)
		}
		if got := onDisk(t, r.loc(dir, "ch", "p0")); !slices.Equal(got, span(200, 299)) {
			t.Errorf("%s files %v, want 200..299", r.repID, got)
		}
		if _, err := os.Stat(r.loc(dir, "ch", "p0").InitPath()); err != nil {
			t.Errorf("%s lost its init: %v", r.repID, err)
		}
		wantFiles += 200
		wantBytes += 200 * int64(r.size)
	}
	first := func(repID, asID string) float64 {
		s := rt.liveIndex.FindRep("p0", asID, repID).Held()[0]
		return s.StartSec()
	}
	if v, a := first("v0", "0"), first("a0", "1"); v != a || v != 400 {
		t.Errorf("first kept starts: video %v, audio %v; want both 400", v, a)
	}
	if files, bytes := rec.total(); files != wantFiles || bytes != wantBytes {
		t.Errorf("lost %d files, %d bytes; want %d, %d", files, bytes, wantFiles, wantBytes)
	}

	ch := rt.Serving().Channel
	mpd, err := m.presentations.DASHNow(ch)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range dashTrimReps {
		got := manifestNumbers(t, mpd, r.repID)
		if !slices.Equal(got, span(200, 299)) {
			t.Errorf("manifest lists %s %v, want 200..299", r.repID, got)
		}
		for _, n := range got {
			if !store.SegmentOnDisk(r.loc(dir, "ch", "p0").Dir(), n) {
				t.Errorf("manifest lists %s %d, which is no file", r.repID, n)
			}
		}
	}
	for _, r := range dashTrimReps[:2] {
		pl, err := m.presentations.Media(ch, r.repID)
		if err != nil {
			t.Fatal(err)
		}
		got := playlistNumbers(t, pl)
		if !slices.Equal(got, span(200, 299)) {
			t.Errorf("playlist of %s lists %v, want 200..299\n%s", r.repID, got, pl)
		}
		for _, n := range got {
			if !store.SegmentOnDisk(r.loc(dir, "ch", "p0").Dir(), n) {
				t.Errorf("playlist lists %s %d, which is no file", r.repID, n)
			}
		}
	}

	info, _ := m.Channel("ch")
	raw, _ := json.Marshal(info.Status.History)
	want := fmt.Sprintf(`{"mode":"limited","max_age_seconds":200,"trimmed_files":%d,"trimmed_bytes":%d,"last_trimmed_at":%q}`,
		wantFiles, wantBytes, trimBase.Format(time.RFC3339Nano))
	if string(raw) != want {
		t.Errorf("status.history %s\nwant %s", raw, want)
	}
	check()
}

// manifestNumbers is the segment numbers a DASH manifest's SegmentTimeline
// lists for repID: its startNumber, then one per S and repeat.
func manifestNumbers(t *testing.T, mpd []byte, repID string) []uint64 {
	t.Helper()
	doc := string(mpd)
	at := strings.Index(doc, `id="`+repID+`"`)
	if at < 0 {
		t.Fatalf("manifest has no %s:\n%s", repID, doc)
	}
	// The AdaptationSet holding the Representation.
	start := strings.LastIndex(doc[:at], "<AdaptationSet")
	end := strings.Index(doc[at:], "</AdaptationSet>") + at
	as := doc[start:end]
	sn := regexp.MustCompile(`startNumber="(\d+)"`).FindStringSubmatch(as)
	if sn == nil {
		t.Fatalf("no startNumber for %s:\n%s", repID, as)
	}
	n, _ := strconv.ParseUint(sn[1], 10, 64)
	var out []uint64
	for _, s := range regexp.MustCompile(`<S [^>]*?/>`).FindAllString(as, -1) {
		r := 0
		if m := regexp.MustCompile(`\br="(-?\d+)"`).FindStringSubmatch(s); m != nil {
			r, _ = strconv.Atoi(m[1])
		}
		for range r + 1 {
			out = append(out, n)
			n++
		}
	}
	return out
}

// startDASHFixture writes the three dashTrimReps, segments 0..n-1 of 2 s,
// files an hour old, into period p0 of channel ch, starts it under cfg and
// accepts an MPD listing p0.
func startDASHFixture(t *testing.T, gw gocfg.Config, cfg Config, n uint64) (*Manager, *channelRuntime) {
	t.Helper()
	for _, r := range dashTrimReps {
		writeTrimSegments(t, gw.Store.DataDir, "ch", "p0", r, 0, n-1, 2, trimBase.Add(-time.Hour))
	}
	m := newTestManager(t, gw)
	t.Cleanup(m.StopAll)
	rt := trimTestChannel(t, m, "ch", cfg)
	acceptMPD(t, rt, "p0")
	t.Cleanup(protectedFiles(t, gw.Store.DataDir, "ch", "p0"))
	return m, rt
}

// assertHeld checks every dashTrimRep of period p0 holds exactly want, in the
// index and on disk.
func assertHeld(t *testing.T, rt *channelRuntime, dataDir string, want []uint64) {
	t.Helper()
	for _, r := range dashTrimReps {
		if got := heldNumbers(rt, "p0", r.asID, r.repID); !slices.Equal(got, want) {
			t.Errorf("%s holds %v, want %v", r.repID, short(got), short(want))
		}
		if got := onDisk(t, r.loc(dataDir, "ch", "p0")); !slices.Equal(got, want) {
			t.Errorf("%s files %v, want %v", r.repID, short(got), short(want))
		}
	}
}

// short shows a run of numbers as first..last when it is one.
func short(ns []uint64) string {
	if len(ns) > 2 && ns[len(ns)-1]-ns[0] == uint64(len(ns)-1) {
		return fmt.Sprintf("%d..%d", ns[0], ns[len(ns)-1])
	}
	return fmt.Sprint(ns)
}

// mediaBytes is what the tracker's last walk of ch found, staging aside.
func mediaBytes(t *testing.T, m *Manager) int64 {
	t.Helper()
	got, ok := m.usage.Measured("ch")
	if !ok {
		t.Fatal("no walk")
	}
	return got.Data - got.Staging
}

// The byte rule cuts on a fresh walk until the figure is at most the limit,
// and by less than one position of the three tracks more; on the figure
// that walk set, after a step, it deletes nothing more.
func TestHistoryByteRuleCutsToTheLimit(t *testing.T) {
	const limit = 200000
	gw := trimGateway(t)
	m, rt := startDASHFixture(t, gw, limitedDASH("", strconv.Itoa(limit)+"B"), 300)
	m.usage.Walk("ch")
	if before := mediaBytes(t, m); before <= limit {
		t.Fatalf("fixture holds %d bytes, not over %d", before, limit)
	}

	mustPass(t, rt)
	files := rt.trimmer.counters().files
	if files == 0 {
		t.Fatal("the byte rule deleted nothing")
	}
	// A second pass on the figure the walk set before the step deletes
	// nothing, though the step's Lost moved it.
	mustPass(t, rt)
	if got := rt.trimmer.counters().files; got != files {
		t.Errorf("a pass on the unrefreshed figure deleted %d more", got-files)
	}
	m.usage.Walk("ch")
	after := mediaBytes(t, m)
	// One position frees a segment of each track: 1000 + 200 + 50 bytes.
	const position = 1250
	if after > limit || after <= limit-position {
		t.Errorf("figure after the trim %d, want in (%d, %d]", after, limit-position, limit)
	}
	first := heldNumbers(rt, "p0", "0", "v0")[0]
	assertHeld(t, rt, gw.Store.DataDir, span(first, 299))
	mustPass(t, rt)
	if got := rt.trimmer.counters(); got.files != files || got.overLimit {
		t.Errorf("a pass under the limit: %+v, want %d files and not over", got, files)
	}
}

// fakeUsage is a disk figure a test sets.
type fakeUsage struct {
	mu       sync.Mutex
	m        diskusage.Measured
	walked   bool
	requests int
}

func (f *fakeUsage) Measured(string) (diskusage.Measured, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.m, f.walked
}

func (f *fakeUsage) Request(string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests++
}

// A walk that began before the last deleting step ended does not count it,
// so the byte rule waits for the next, asking for one walk only; one that
// began after is used.
func TestHistoryByteRuleWaitsForAWalkAfterTheLastStep(t *testing.T) {
	gw := trimGateway(t)
	_, rt := startDASHFixture(t, gw, limitedDASH("", "1000000B"), 300)
	fake := &fakeUsage{walked: true}
	rt.trimmer.usage = fake
	rt.trimmer.lastStep = time.Now()
	fake.m.Data = 10_000_000
	fake.m.WalkStart = rt.trimmer.lastStep.Add(-time.Millisecond)

	mustPass(t, rt)
	mustPass(t, rt)
	assertHeld(t, rt, gw.Store.DataDir, span(0, 299))
	if fake.requests != 1 {
		t.Errorf("%d walks asked for, want 1", fake.requests)
	}
	fake.m.WalkStart = time.Now()
	mustPass(t, rt)
	if rt.trimmer.counters().files == 0 {
		t.Error("a walk begun after the last step was not used")
	}
	if fake.requests != 2 {
		t.Errorf("%d walks asked for after a deleting step, want 2", fake.requests)
	}
}

// Bytes the walk found in the decrypt staging directory are not media and
// add no excess.
func TestHistoryByteRuleLeavesStagingOut(t *testing.T) {
	gw := trimGateway(t)
	dir := gw.Store.DataDir
	for _, r := range dashTrimReps {
		writeTrimSegments(t, dir, "ch", "p0", r, 0, 299, 2, trimBase.Add(-time.Hour))
	}
	probe := newTestManager(t, gw)
	probe.usage.Walk("ch")
	media := mediaBytes(t, probe)
	// Room for the origin MPD the accept saves.
	limit := media + 8192
	staging := filepath.Join(store.ChannelDir(dir, "ch"), store.StagingDirName, "0", "big")
	if err := os.MkdirAll(filepath.Dir(staging), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staging, make([]byte, 100_000), 0o644); err != nil {
		t.Fatal(err)
	}
	m := newTestManager(t, gw)
	t.Cleanup(m.StopAll)
	rt := trimTestChannel(t, m, "ch", limitedDASH("", strconv.FormatInt(limit, 10)+"B"))
	acceptMPD(t, rt, "p0")
	t.Cleanup(protectedFiles(t, dir, "ch"))
	m.usage.Walk("ch")
	if got, _ := m.usage.Measured("ch"); got.Staging != 100_000 || got.Data <= limit {
		t.Fatalf("walk %+v: want the staging bytes counted in Data and over %d", got, limit)
	}
	mustPass(t, rt)
	assertHeld(t, rt, dir, span(0, 299))
}

// When the live window alone is over the byte limit the byte rule cuts to
// the window and no further, and says so; one warning per streak.
func TestHistoryByteRuleOverLimitKeepsTheWindow(t *testing.T) {
	var logs lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	gw := trimGateway(t)
	m, rt := startDASHFixture(t, gw, limitedDASH("", "1000B"), 300)
	m.usage.Walk("ch")
	mustPass(t, rt)
	// 60 s of 2 s segments: the newest 30.
	assertHeld(t, rt, gw.Store.DataDir, span(270, 299))
	if !rt.trimmer.counters().overLimit {
		t.Error("over_limit not set")
	}
	m.usage.Walk("ch")
	mustPass(t, rt)
	assertHeld(t, rt, gw.Store.DataDir, span(270, 299))
	info, _ := m.Channel("ch")
	if raw, _ := json.Marshal(info.Status.History); !strings.Contains(string(raw), `"over_limit":true`) {
		t.Errorf("status.history %s, want over_limit true", raw)
	}
	if n := strings.Count(logs.String(), "over history_max_bytes"); n != 1 {
		t.Errorf("%d over-limit warnings, want 1:\n%s", n, logs.String())
	}
}

// A DASH runtime trims nothing before it has accepted an MPD, whatever its
// limits would delete: what is listed is unknown until then.
func TestHistoryNoPassBeforeTheFirstMPD(t *testing.T) {
	gw := trimGateway(t)
	dir := gw.Store.DataDir
	for _, r := range dashTrimReps {
		writeTrimSegments(t, dir, "ch", "p0", r, 0, 299, 2, trimBase.Add(-time.Hour))
	}
	m := newTestManager(t, gw)
	t.Cleanup(m.StopAll)
	rt := trimTestChannel(t, m, "ch", limitedDASH("1s", "1000B"))
	t.Cleanup(protectedFiles(t, dir, "ch"))
	m.usage.Walk("ch")
	mustPass(t, rt)
	assertHeld(t, rt, dir, span(0, 299))
	acceptMPD(t, rt, "p0")
	m.usage.Walk("ch")
	mustPass(t, rt)
	assertHeld(t, rt, dir, span(270, 299))
}

// Unlisted periods are trimmed oldest first by the age of their files,
// never by ID: "0f3c" sorts first but is newer than "e91a". The listed
// period is never removed whole and keeps one segment per Representation.
func TestHistoryUnlistedPeriodsGoOldestByMtime(t *testing.T) {
	gw := trimGateway(t)
	gw.Window.Depth = 0
	dir := gw.Store.DataDir
	for _, r := range dashTrimReps {
		writeTrimSegments(t, dir, "ch", "e91a", r, 0, 49, 2, trimBase.Add(-3*time.Hour))
		writeTrimSegments(t, dir, "ch", "0f3c", r, 0, 49, 2, trimBase.Add(-2*time.Hour))
		writeTrimSegments(t, dir, "ch", "p0", r, 0, 299, 2, trimBase.Add(-time.Hour))
	}
	m := newTestManager(t, gw)
	t.Cleanup(m.StopAll)
	// 700 s: p0 holds 600 s, so 0f3c (100 s) is under the age and e91a,
	// behind both, over it.
	rt := trimTestChannel(t, m, "ch", limitedDASH("700s", ""))
	acceptMPD(t, rt, "p0")
	t.Cleanup(protectedFiles(t, dir, "ch", "p0", "0f3c"))
	mustPass(t, rt)
	for _, r := range dashTrimReps {
		if got := heldNumbers(rt, "e91a", r.asID, r.repID); len(got) != 0 {
			t.Errorf("e91a %s holds %v, want none", r.repID, short(got))
		}
		if got := heldNumbers(rt, "0f3c", r.asID, r.repID); !slices.Equal(got, span(0, 49)) {
			t.Errorf("0f3c %s holds %v, want 0..49", r.repID, short(got))
		}
		if got := heldNumbers(rt, "p0", r.asID, r.repID); !slices.Equal(got, span(0, 299)) {
			t.Errorf("p0 %s holds %v, want 0..299", r.repID, short(got))
		}
	}
	if _, err := os.Stat(filepath.Join(store.PeriodsDir(dir, "ch"), "e91a")); !os.IsNotExist(err) {
		t.Errorf("e91a's directory: %v, want gone", err)
	}
}

// A listed period behind another listed one, all of it older than the age,
// keeps its newest segment in each Representation, with its init and
// sidecar; an unlisted period of the same age goes whole, but for the
// directories that hold a file a trim must keep. A restart over that tree
// still serves what remains (design risk R3: a period left only its
// origin.mpd).
func TestHistoryWholePeriodAndKeepOne(t *testing.T) {
	gw := trimGateway(t)
	gw.Window.Depth = 0
	dir := gw.Store.DataDir
	for _, r := range dashTrimReps {
		writeTrimSegments(t, dir, "ch", "gone", r, 0, 49, 2, trimBase.Add(-4*time.Hour))
		writeTrimSegments(t, dir, "ch", "kept", r, 0, 49, 2, trimBase.Add(-3*time.Hour))
		writeTrimSegments(t, dir, "ch", "old", r, 0, 49, 2, trimBase.Add(-2*time.Hour))
		writeTrimSegments(t, dir, "ch", "p0", r, 0, 99, 2, trimBase.Add(-time.Hour))
	}
	m := newTestManager(t, gw)
	t.Cleanup(m.StopAll)
	rt := trimTestChannel(t, m, "ch", limitedDASH("150s", ""))
	acceptMPD(t, rt, "old", "p0")
	// "kept" keeps its origin.mpd and a decrypt.json, so its period and
	// video AdaptationSet directories stay; "gone" keeps nothing.
	check := protectedFiles(t, dir, "ch", "kept", "old", "p0")
	mustPass(t, rt)

	for _, r := range dashTrimReps {
		for _, p := range []string{"gone", "kept"} {
			if got := heldNumbers(rt, p, r.asID, r.repID); len(got) != 0 {
				t.Errorf("%s %s holds %v, want none", p, r.repID, short(got))
			}
			if _, err := os.Stat(r.loc(dir, "ch", p).Dir()); !os.IsNotExist(err) {
				t.Errorf("%s %s directory: %v, want gone", p, r.repID, err)
			}
		}
		old := r.loc(dir, "ch", "old")
		if got := heldNumbers(rt, "old", r.asID, r.repID); !slices.Equal(got, []uint64{49}) {
			t.Errorf("old %s holds %v, want [49]", r.repID, got)
		}
		if got := onDisk(t, old); !slices.Equal(got, []uint64{49}) {
			t.Errorf("old %s files %v, want [49]", r.repID, got)
		}
		for _, f := range []string{old.InitPath(), old.SidecarPath()} {
			if _, err := os.Stat(f); err != nil {
				t.Errorf("listed period lost %s: %v", f, err)
			}
		}
		// p0 is 200 s; its newest 150 s stay.
		if got := heldNumbers(rt, "p0", r.asID, r.repID); !slices.Equal(got, span(25, 99)) {
			t.Errorf("p0 %s holds %v, want 25..99", r.repID, short(got))
		}
	}
	periods := store.PeriodsDir(dir, "ch")
	if _, err := os.Stat(filepath.Join(periods, "gone")); !os.IsNotExist(err) {
		t.Errorf("gone's period directory: %v, want removed", err)
	}
	keptAS := dashTrimReps[0].loc(dir, "ch", "kept").ASDir()
	if _, err := os.Stat(keptAS); err != nil {
		t.Errorf("kept's video AdaptationSet directory with decrypt.json: %v", err)
	}
	for _, r := range dashTrimReps[1:] {
		if _, err := os.Stat(r.loc(dir, "ch", "kept").ASDir()); !os.IsNotExist(err) {
			t.Errorf("kept's empty %s AdaptationSet directory: %v, want removed", r.media, err)
		}
	}
	if got := rt.trimmer.counters().files; got != 3*(50+50+49+25) {
		t.Errorf("trimmed %d files, want %d", got, 3*(50+50+49+25))
	}
	check()

	// R3: restart over the tree, "kept" now an origin.mpd and an
	// AdaptationSet directory with only a decrypt.json.
	if err := m.Stop("ch"); err != nil {
		t.Fatal(err)
	}
	rt = trimTestChannel(t, m, "ch", limitedDASH("150s", ""))
	acceptMPD(t, rt, "old", "p0")
	ch := rt.Serving().Channel
	mpd, err := m.presentations.DASHNow(ch)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(mpd), `id="kept"`) || strings.Contains(string(mpd), `id="gone"`) {
		t.Errorf("manifest describes an emptied period:\n%s", mpd)
	}
	for _, r := range dashTrimReps[:2] {
		pl, err := m.presentations.Media(ch, r.repID)
		if err != nil {
			t.Fatal(err)
		}
		got := playlistNumbers(t, pl)
		want := append([]uint64{49}, span(25, 99)...)
		if !slices.Equal(got, want) {
			t.Errorf("%s playlist after the restart lists %v, want [49 25..99]\n%s", r.repID, got, pl)
		}
	}
	for _, p := range []string{"old", "p0"} {
		if !strings.Contains(string(mpd), `id="`+p+`"`) {
			t.Errorf("manifest after the restart lacks period %s", p)
		}
	}
}

// Files copied in with fresh modification times stay, though the age rule
// would take them: a prefix stops at the first one.
func TestHistoryFreshFilesSurviveTheAgeRule(t *testing.T) {
	gw := trimGateway(t)
	dir := gw.Store.DataDir
	for _, r := range dashTrimReps {
		writeTrimSegments(t, dir, "ch", "p0", r, 0, 299, 2, trimBase.Add(-time.Hour))
		for n := uint64(100); n < 150; n++ {
			fresh := trimBase.Add(-10 * time.Second)
			if err := os.Chtimes(r.loc(dir, "ch", "p0").SegmentPath(n, r.ext), fresh, fresh); err != nil {
				t.Fatal(err)
			}
		}
	}
	m := newTestManager(t, gw)
	t.Cleanup(m.StopAll)
	rt := trimTestChannel(t, m, "ch", limitedDASH("200s", ""))
	acceptMPD(t, rt, "p0")
	t.Cleanup(protectedFiles(t, dir, "ch", "p0"))
	mustPass(t, rt)
	assertHeld(t, rt, dir, span(100, 299))
}

// A file the trimmer cannot stat for a reason other than its absence counts
// as just modified, which keeps it and everything after it.
func TestHistoryUnstatableFileIsKept(t *testing.T) {
	gw := trimGateway(t)
	_, rt := startDASHFixture(t, gw, limitedDASH("200s", ""), 300)
	rt.trimmer.lstat = func(path string) (fs.FileInfo, error) {
		if strings.HasSuffix(path, "/50"+store.ExtTS) {
			return nil, fs.ErrPermission
		}
		return os.Lstat(path)
	}
	mustPass(t, rt)
	for _, r := range dashTrimReps[:2] {
		if got := heldNumbers(rt, "p0", r.asID, r.repID); !slices.Equal(got, span(50, 299)) {
			t.Errorf("%s holds %v, want 50..299", r.repID, short(got))
		}
	}
}

// After a trim and a restart, the rebuilt index lets go of every trimmed
// number, so the DASH watcher of the new runtime asks the origin for none
// of them, though the origin still lists them all.
func TestHistoryRestartFetchesNoTrimmedNumber(t *testing.T) {
	gw := trimGateway(t)
	dir := gw.Store.DataDir
	for _, r := range dashTrimReps {
		writeTrimSegments(t, dir, "ch", "p0", r, 0, 299, 2, trimBase.Add(-time.Hour))
	}
	origin := newListingOrigin(t)
	cfg := limitedDASH("200s", "")
	cfg.SourceURL = origin.url()
	m := newTestManager(t, gw)
	t.Cleanup(m.StopAll)
	rt := trimTestChannel(t, m, "ch", cfg)
	waitForMPD(t, rt)
	check := protectedFiles(t, dir, "ch", "p0")
	mustPass(t, rt)
	assertHeld(t, rt, dir, span(200, 299))
	check()

	if err := m.Stop("ch"); err != nil {
		t.Fatal(err)
	}
	origin.reset()
	rt = trimTestChannel(t, m, "ch", cfg)
	for _, r := range dashTrimReps {
		if got := heldNumbers(rt, "p0", r.asID, r.repID); !slices.Equal(got, span(200, 299)) {
			t.Errorf("rebuilt %s holds %v, want 200..299", r.repID, short(got))
		}
	}
	waitForMPD(t, rt)
	// Two more polls, so the watcher has planned against what it holds.
	origin.waitPolls(t, 3)
	if got := origin.below(200); len(got) != 0 {
		t.Errorf("the restarted channel asked for trimmed numbers %v", got)
	}
}

func waitForMPD(t *testing.T, rt *channelRuntime) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for rt.watcher.Description().Live() == nil {
		if time.Now().After(deadline) {
			t.Fatal("the watcher accepted no MPD")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Static ingesting, Transitioning, VOD and VOD failed channels are never
// trimmed.
func TestHistoryTrimsOnlyLive(t *testing.T) {
	for name, enter := range map[string]func(rt *channelRuntime){
		"static ingesting": func(rt *channelRuntime) { rt.modes.PromoteStatic() },
		"transitioning":    func(rt *channelRuntime) { rt.modes.Claim(claimManual) },
		"vod":              func(rt *channelRuntime) { rt.modes.Claim(claimManual); rt.modes.Complete() },
		"vod failed":       func(rt *channelRuntime) { rt.modes.Claim(claimManual); rt.modes.Fail() },
	} {
		t.Run(name, func(t *testing.T) {
			gw := trimGateway(t)
			_, rt := startDASHFixture(t, gw, limitedDASH("200s", ""), 300)
			enter(rt)
			mustPass(t, rt)
			assertHeld(t, rt, gw.Store.DataDir, span(0, 299))
		})
	}
}

// A transition claimed between two steps of a pass stops it: the next step
// deletes nothing.
func TestHistoryTransitionBetweenStepsStopsThePass(t *testing.T) {
	gw := trimGateway(t)
	_, rt := startDASHFixture(t, gw, limitedDASH("200s", ""), 300)
	rt.trimmer.stepFiles = 90
	exclusive := rt.trimmer.exclusive
	steps := 0
	rt.trimmer.exclusive = func(ctx context.Context, fn func() error) error {
		err := exclusive(ctx, fn)
		if steps++; steps == 1 {
			rt.modes.Claim(claimManual)
		}
		return err
	}
	mustPass(t, rt)
	// The first step: 30 positions of the three tracks.
	assertHeld(t, rt, gw.Store.DataDir, span(30, 299))
	if steps != 2 {
		t.Errorf("%d steps ran, want the first and the one that refused", steps)
	}
}

// A VOD transition racing a pass sees whole steps: the VOD index it builds
// names only files that exist. Run under -race, repeated.
func TestHistoryPassRacingTheVODTransition(t *testing.T) {
	for i := range 3 {
		gw := trimGateway(t)
		dir := gw.Store.DataDir
		for _, r := range dashTrimReps {
			writeTrimSegments(t, dir, "ch", "p0", r, 0, 299, 2, trimBase.Add(-time.Hour))
		}
		m := newTestManager(t, gw)
		rt := trimTestChannel(t, m, "ch", limitedDASH("200s", ""))
		acceptMPD(t, rt, "p0")
		rt.trimmer.stepFiles = 30
		done := make(chan error, 1)
		go func() { done <- rt.trimmer.pass(context.Background()) }()
		if err := m.TransitionToVOD("ch"); err != nil {
			t.Fatal(err)
		}
		waitForMode(t, rt, ModeVOD, 10*time.Second)
		if err := <-done; err != nil && !errors.Is(err, pipeline.ErrStopped) {
			t.Fatalf("iteration %d: pass: %v", i, err)
		}
		vod := rt.VODIndex()
		if vod == nil {
			t.Fatal("no VOD index")
		}
		n := 0
		vod.ForEachRep(func(ref index.RepRef, rep *index.RepresentationState) {
			for _, s := range rep.Held() {
				n++
				if _, err := os.Stat(s.Path); err != nil {
					t.Errorf("iteration %d: the VOD index names %s %d, which is gone", i, ref.RepID, s.SegNo)
				}
			}
		})
		if n < 3*100 {
			t.Errorf("iteration %d: the VOD index holds %d segments, want at least the 300 kept", i, n)
		}
		m.StopAll()
	}
}

// The withheld record of a segment that plays before what a step leaves
// ends with the step.
func TestHistoryStepEndsWithheldRecordsBeforeTheCut(t *testing.T) {
	const d = withheldVideoTS // one second
	c := newLimitedWithheldChannel(t)
	for n := uint64(10); n <= 20; n++ {
		c.storeVideo(n, d)
	}
	for n := uint64(1); n <= 3; n++ {
		c.withholdVideo(t, n, d)
	}
	h := &historyTrimmer{
		id: "c", dataDir: c.dir,
		hist:        gocfg.HistoryConfig{History: gocfg.HistoryLimited, MaxAgeDuration: 5 * time.Second},
		ci:          c.ci,
		mode:        func() ChannelMode { return ModeLive },
		listing:     func() historyListing { return historyListing{order: []string{"p0"}, ok: true} },
		exclusive:   func(_ context.Context, fn func() error) error { return fn() },
		trimmed:     c.r.Trimmed,
		usage:       &fakeUsage{},
		now:         func() time.Time { return trimBase },
		lstat:       os.Lstat,
		removeFiles: store.RemoveFiles,
		stepFiles:   historyStepFiles,
	}
	if err := h.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	// 10..20 are 1 s each; the newest 5 s are 16..20.
	if got := heldNumbersIn(c.ci, "p0", "0", "v0"); !slices.Equal(got, span(16, 20)) {
		t.Fatalf("holds %v, want 16..20", got)
	}
	if got := c.vodVideo(t); !slices.Equal(got, span(16, 20)) {
		t.Errorf("VOD video %v, want 16..20: the withheld 1..3 play before the cut", got)
	}
}

func heldNumbersIn(ci *index.ChannelIndex, period, asID, repID string) []uint64 {
	var out []uint64
	for _, s := range ci.FindRep(period, asID, repID).Held() {
		out = append(out, s.SegNo)
	}
	return out
}

// 2500 candidates take two steps and end exactly where one step ends. The
// first step deletes 2000 files on the processor's goroutine; its time is
// logged (design risk R1).
func TestHistoryStepsEndLikeOneStep(t *testing.T) {
	run := func(stepFiles int) (state map[string][]uint64, steps int, first time.Duration, perStep []int) {
		gw := trimGateway(t)
		dir := gw.Store.DataDir
		reps := dashTrimReps[:2]
		for _, r := range reps {
			writeTrimSegments(t, dir, "ch", "p0", r, 0, 1349, 2, trimBase.Add(-time.Hour))
		}
		m := newTestManager(t, gw)
		defer m.StopAll()
		rt := trimTestChannel(t, m, "ch", limitedDASH("200s", ""))
		acceptMPD(t, rt, "p0")
		defer protectedFiles(t, dir, "ch", "p0")()
		rt.trimmer.stepFiles = stepFiles
		exclusive := rt.trimmer.exclusive
		rt.trimmer.exclusive = func(ctx context.Context, fn func() error) error {
			start := time.Now()
			perStep = append(perStep, 0)
			err := exclusive(ctx, fn)
			if steps++; steps == 1 {
				first = time.Since(start)
			}
			return err
		}
		remove := rt.trimmer.removeFiles
		rt.trimmer.removeFiles = func(paths []string, lost func(int64)) {
			perStep[len(perStep)-1] += len(paths)
			remove(paths, lost)
		}
		mustPass(t, rt)
		state = map[string][]uint64{}
		for _, r := range reps {
			state[r.repID+" held"] = heldNumbers(rt, "p0", r.asID, r.repID)
			state[r.repID+" disk"] = onDisk(t, r.loc(dir, "ch", "p0"))
		}
		c := rt.trimmer.counters()
		state["counters"] = []uint64{uint64(c.files), uint64(c.bytes)}
		return state, steps, first, perStep
	}
	stepped, steps, first, perStep := run(historyStepFiles)
	whole, wholeSteps, _, _ := run(1 << 20)
	if steps != 2 || wholeSteps != 1 || !slices.Equal(perStep, []int{2000, 500}) {
		t.Errorf("%d steps deleting %v and %d step, want 2 deleting [2000 500] and 1", steps, perStep, wholeSteps)
	}
	if !maps.EqualFunc(stepped, whole, slices.Equal[[]uint64]) {
		t.Errorf("two steps end at %v\none step at %v", stepped, whole)
	}
	if got := stepped["v0 held"]; !slices.Equal(got, span(1250, 1349)) {
		t.Errorf("v0 holds %v, want 1250..1349", short(got))
	}
	t.Logf("a %d-file step held the processor for %v", historyStepFiles, first)
}

// A low-space hold does not stop an age pass, and the pass changes nothing
// about the hold.
func TestHistoryTrimsDuringALowSpaceHold(t *testing.T) {
	gw := trimGateway(t)
	gw.Store.LowSpace.WarnBytes, gw.Store.LowSpace.StopBytes = 2<<30, 1<<30
	m, rt := startDASHFixture(t, gw, limitedDASH("200s", ""), 300)
	m.lowSpace.Observe(1, 1<<40, nil)
	if !m.ingestHeld(rt) {
		t.Fatal("ingest is not held")
	}
	mustPass(t, rt)
	assertHeld(t, rt, gw.Store.DataDir, span(200, 299))
	if !m.ingestHeld(rt) || rt.Mode() != ModeLive {
		t.Errorf("after the pass: held %v, mode %s", m.ingestHeld(rt), rt.Mode())
	}
}

// An HLS channel lists every period at or above the lowest one a variant
// still writes; below it, periods are trimmed by age like DASH's unlisted
// ones, the oldest whole.
func TestHistoryHLSPeriodsBelowTheWrittenOneAreUnlisted(t *testing.T) {
	gw := trimGateway(t)
	dir := gw.Store.DataDir
	reps := []trimRepFixture{
		{index.MediaVideo, "0", "v0", store.ExtTS, 90000, 1000},
		{index.MediaAudio, "1", "a0", store.ExtTS, 48000, 200},
	}
	for i, p := range []string{"0", "1", "2"} {
		for _, r := range reps {
			writeTrimSegments(t, dir, "hls", p, r, 0, 99, 2, trimBase.Add(-time.Duration(4-i)*time.Hour))
		}
	}
	m := newTestManager(t, gw)
	t.Cleanup(m.StopAll)
	cfg := deadChannel()
	cfg.History, cfg.HistoryMaxAge = "limited", "300s"
	rt, err := m.startForTest(context.Background(), "hls", cfg)
	if err != nil {
		t.Fatal(err)
	}
	rt.trimmer.now = func() time.Time { return trimBase }
	t.Cleanup(protectedFiles(t, dir, "hls", "1", "2"))
	mustPass(t, rt)
	for _, r := range reps {
		if got := heldNumbersIn(rt.liveIndex, "0", r.asID, r.repID); len(got) != 0 {
			t.Errorf("period 0 %s holds %v, want none", r.repID, short(got))
		}
		// Period 2 holds 200 s; period 1's newest 100 s stay.
		if got := heldNumbersIn(rt.liveIndex, "1", r.asID, r.repID); !slices.Equal(got, span(50, 99)) {
			t.Errorf("period 1 %s holds %v, want 50..99", r.repID, short(got))
		}
		if got := heldNumbersIn(rt.liveIndex, "2", r.asID, r.repID); !slices.Equal(got, span(0, 99)) {
			t.Errorf("period 2 %s holds %v, want 0..99", r.repID, short(got))
		}
	}
	if _, err := os.Stat(filepath.Join(store.PeriodsDir(dir, "hls"), "0")); !os.IsNotExist(err) {
		t.Errorf("period 0's directory: %v, want gone", err)
	}
}

// listingOrigin serves a dynamic MPD whose live window lists segments 0
// onwards of period p0, 2 s each, the newest ending now, and answers 404 for
// every segment, recording which numbers were asked for.
type listingOrigin struct {
	srv *httptest.Server
	ast time.Time

	mu    sync.Mutex
	asked []uint64
	polls int
}

var segmentRequest = regexp.MustCompile(`^/[vat](\d+)\.(?:m4s|vtt)$`)

func newListingOrigin(t *testing.T) *listingOrigin {
	t.Helper()
	o := &listingOrigin{ast: time.Now().Add(-600 * time.Second)}
	o.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/live.mpd" {
			o.mu.Lock()
			o.polls++
			o.mu.Unlock()
			raw, _ := trimMPD(t, "p0")
			doc := strings.Replace(string(raw), "2026-01-01T00:00:00Z", o.ast.UTC().Format(time.RFC3339), 1)
			doc = strings.Replace(doc, `timeShiftBufferDepth="PT60S"`, `timeShiftBufferDepth="PT1000S"`, 1)
			w.Header().Set("Content-Type", "application/dash+xml")
			_, _ = w.Write([]byte(doc))
			return
		}
		if m := segmentRequest.FindStringSubmatch(r.URL.Path); m != nil {
			n, _ := strconv.ParseUint(m[1], 10, 64)
			o.mu.Lock()
			o.asked = append(o.asked, n)
			o.mu.Unlock()
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(o.srv.Close)
	return o
}

func (o *listingOrigin) url() string { return o.srv.URL + "/live.mpd" }

func (o *listingOrigin) reset() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.asked, o.polls = nil, 0
}

// waitPolls waits until the MPD was polled n times since the last reset.
func (o *listingOrigin) waitPolls(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		o.mu.Lock()
		polls := o.polls
		o.mu.Unlock()
		if polls >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d polls, want %d", polls, n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// below is the segment numbers under n that were asked for.
func (o *listingOrigin) below(n uint64) []uint64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []uint64
	for _, a := range o.asked {
		if a < n {
			out = append(out, a)
		}
	}
	return out
}

// A listed period keeps its newest held segment even when a file the index
// lacks is numbered above it: emptying the Representation in the index would
// leave a restart nothing to resume it from.
func TestHistoryListedRepKeepsItsNewestHeldSegment(t *testing.T) {
	gw := trimGateway(t)
	gw.Window.Depth = 0
	dir := gw.Store.DataDir
	for _, r := range dashTrimReps {
		writeTrimSegments(t, dir, "ch", "old", r, 0, 49, 2, trimBase.Add(-2*time.Hour))
		writeTrimSegments(t, dir, "ch", "p0", r, 0, 99, 2, trimBase.Add(-time.Hour))
		// 50 has no sidecar record: the rebuild cannot time it, so the
		// index lacks it.
		extra := r.loc(dir, "ch", "old").SegmentPath(50, r.ext)
		if err := os.WriteFile(extra, []byte{0x47}, 0o644); err != nil {
			t.Fatal(err)
		}
		old := trimBase.Add(-2 * time.Hour)
		if err := os.Chtimes(extra, old, old); err != nil {
			t.Fatal(err)
		}
	}
	m := newTestManager(t, gw)
	t.Cleanup(m.StopAll)
	rt := trimTestChannel(t, m, "ch", limitedDASH("150s", ""))
	acceptMPD(t, rt, "old", "p0")
	t.Cleanup(protectedFiles(t, dir, "ch", "old", "p0"))
	mustPass(t, rt)
	for _, r := range dashTrimReps {
		if got := heldNumbers(rt, "old", r.asID, r.repID); !slices.Equal(got, []uint64{49}) {
			t.Errorf("old %s holds %v, want [49]", r.repID, got)
		}
		if got := onDisk(t, r.loc(dir, "ch", "old")); !slices.Equal(got, []uint64{49, 50}) {
			t.Errorf("old %s files %v, want [49 50]", r.repID, got)
		}
	}
}

// A file the index lacks goes only with a held number above it, so the
// numbers the index lets go cover it and a DASH watcher does not fetch it
// back: below the newest held segment of a listed period it stays.
func TestHistoryUntimedFileGoesOnlyBelowALetGoNumber(t *testing.T) {
	gw := trimGateway(t)
	gw.Window.Depth = 0
	dir := gw.Store.DataDir
	old := trimBase.Add(-2 * time.Hour)
	for _, r := range dashTrimReps {
		writeTrimSegments(t, dir, "ch", "old", r, 0, 48, 2, old)
		writeTrimSegments(t, dir, "ch", "old", r, 50, 50, 2, old)
		writeTrimSegments(t, dir, "ch", "p0", r, 0, 99, 2, trimBase.Add(-time.Hour))
		extra := r.loc(dir, "ch", "old").SegmentPath(49, r.ext)
		if err := os.WriteFile(extra, []byte{0x47}, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(extra, old, old); err != nil {
			t.Fatal(err)
		}
	}
	m := newTestManager(t, gw)
	t.Cleanup(m.StopAll)
	rt := trimTestChannel(t, m, "ch", limitedDASH("150s", ""))
	acceptMPD(t, rt, "old", "p0")
	t.Cleanup(protectedFiles(t, dir, "ch", "old", "p0"))
	mustPass(t, rt)
	for _, r := range dashTrimReps {
		if got := heldNumbers(rt, "old", r.asID, r.repID); !slices.Equal(got, []uint64{50}) {
			t.Errorf("old %s holds %v, want [50]", r.repID, got)
		}
		if got := onDisk(t, r.loc(dir, "ch", "old")); !slices.Equal(got, []uint64{49, 50}) {
			t.Errorf("old %s files %v, want [49 50]", r.repID, got)
		}
	}
}
