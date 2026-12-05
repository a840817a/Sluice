package export

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/index/indextest"
	"github.com/a840817a/sluice/internal/mp4mux"
	"github.com/a840817a/sluice/internal/store"
)

func TestInspectDefaultSelectionAndUnpublishedSegments(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, "c", "p", "clear", videoRep, audioRep)
	p := Inspect(vodView(t, dir, "c"), Selection{})
	if !p.Eligible || len(p.Reasons) != 0 {
		t.Fatalf("not eligible: %+v", p.Reasons)
	}
	if p.Default.VideoRep != "v" || !slices.Equal(p.Default.AudioReps, []string{"a"}) {
		t.Fatalf("default = %+v", p.Default)
	}
	if p.Selection.VideoRep != "v" {
		t.Fatalf("an empty selection must evaluate the default, got %+v", p.Selection)
	}
	// The audio's fifth segment never passes the A/V barrier. It is stored,
	// so it is part of the export.
	var want int64
	for _, r := range []fixRep{videoRep, audioRep} {
		files, _ := filepath.Glob(filepath.Join(loc(dir, "c", "p", r).Dir(), "*.m4s"))
		for _, f := range files {
			fi, _ := os.Stat(f)
			want += fi.Size()
		}
	}
	if p.EstimatedBytes != want {
		t.Fatalf("estimate = %d, want every stored segment: %d", p.EstimatedBytes, want)
	}
	if len(p.Holes) != 0 {
		t.Fatalf("holes: %+v", p.Holes)
	}
	tracks, err := p.Tracks()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mp4mux.Plan(context.Background(), tracks); err != nil {
		t.Fatalf("plan: %v", err)
	}
}

func TestInspectHighestQualityIsTheDefault(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, "c", "p", "clear", videoRep, audioRep)
	// A second video Representation: the same stream under another ID, with
	// one segment less, so the first is the larger.
	small := fixRep{"small", "video", "0", "video/avc1"}
	seed(t, dir, "c", "p", "clear", small)
	if err := os.Remove(loc(dir, "c", "p", small).SegmentPath(4, store.ExtFMP4)); err != nil {
		t.Fatal(err)
	}
	p := Inspect(vodView(t, dir, "c"), Selection{})
	if p.Default.VideoRep != "v" {
		t.Fatalf("default video = %q, want the one with the most bytes at equal size", p.Default.VideoRep)
	}
}

func TestInspectOnDiskSegmentsTheIndexLacks(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, "c", "p", "clear", videoRep, audioRep)
	l := loc(dir, "c", "p", videoRep)
	seg3 := l.SegmentPath(3, store.ExtFMP4)
	hidden := filepath.Join(t.TempDir(), "3.m4s")
	if err := os.Rename(seg3, hidden); err != nil {
		t.Fatal(err)
	}
	// Segment 3 is missing while the index is built, so it records 1, 2, 4.
	v := vodView(t, dir, "c")
	p := Inspect(v, sel("v", "a"))
	if hasCode(p.Reasons, CodeHoles) != true || len(p.Holes) != 1 || p.Holes[0].Count != 1 ||
		p.Holes[0].Ranges[0] != (Range{3, 3}) {
		t.Fatalf("want one hole at segment 3, got reasons %v holes %+v", codes(p.Reasons), p.Holes)
	}
	if !p.Overridable {
		t.Fatal("holes alone must be overridable")
	}
	withHoles := sel("v", "a")
	withHoles.AllowHoles = true
	if p := Inspect(v, withHoles); !p.Eligible || len(p.Holes) != 1 {
		t.Fatalf("allow_holes: eligible=%v holes=%+v reasons=%v", p.Eligible, p.Holes, codes(p.Reasons))
	}

	// The file turns up on disk, which the index never learned of: it is no
	// hole, and it is in the export.
	if err := os.Rename(hidden, seg3); err != nil {
		t.Fatal(err)
	}
	p = Inspect(v, sel("v", "a"))
	if !p.Eligible || len(p.Holes) != 0 {
		t.Fatalf("a segment on disk is not a hole: %v %+v", codes(p.Reasons), p.Holes)
	}
	fi, _ := os.Stat(seg3)
	full := Inspect(vodView(t, dir, "c"), sel("v", "a"))
	if p.EstimatedBytes != full.EstimatedBytes || fi.Size() == 0 {
		t.Fatalf("estimate %d, want %d (with the segment the index lacks)", p.EstimatedBytes, full.EstimatedBytes)
	}
}

func TestInspectPublishedSegmentWithoutFileIsAHole(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, "c", "p", "clear", videoRep, audioRep)
	v := vodView(t, dir, "c")
	if err := os.Remove(loc(dir, "c", "p", videoRep).SegmentPath(2, store.ExtFMP4)); err != nil {
		t.Fatal(err)
	}
	p := Inspect(v, sel("v", "a"))
	if len(p.Holes) != 1 || p.Holes[0].RepID != "v" || p.Holes[0].PeriodID != "p" || !hasCode(p.Reasons, CodeHoles) {
		t.Fatalf("got holes %+v reasons %v", p.Holes, codes(p.Reasons))
	}
}

func TestInspectReasons(t *testing.T) {
	type tc struct {
		name  string
		setup func(t *testing.T, dir string) // seeds "c"
		view  func(v *View)
		sel   Selection
		want  string
		// rawView replaces the built view entirely.
		rawView *View
	}
	clear := func(t *testing.T, dir string) { seed(t, dir, "c", "p", "clear", videoRep, audioRep) }
	cenc := func(t *testing.T, dir string) { seed(t, dir, "c", "p", "cenc", videoRep, audioRep) }
	tests := []tc{
		{name: "channel_not_running", rawView: &View{}, want: CodeChannelNotRunning},
		{name: "not_vod", rawView: &View{Running: true}, want: CodeNotVOD},
		{name: "rep_unknown", setup: clear, sel: sel("nope"), want: CodeRepUnknown},
		{name: "rep_unknown audio as video", setup: clear, sel: sel("a"), want: CodeRepUnknown},
		{name: "rep_unknown video as audio", setup: clear, sel: sel("v", "v"), want: CodeRepUnknown},
		{name: "rep_ambiguous", want: CodeRepAmbiguous, sel: sel("v", "a"), setup: func(t *testing.T, dir string) {
			clear(t, dir)
			// The audio Representation's ID is also the video's, in another AdaptationSet.
			seed(t, dir, "c", "p", "clear", fixRep{"v", "audio", "7", "audio/und/mp4a.40.2"})
		}},
		{name: "rep_missing_in_period", want: CodeRepMissingInPeriod, sel: sel("v", "a"), setup: func(t *testing.T, dir string) {
			clear(t, dir)
			seed(t, dir, "c", "q", "clear", videoRep) // no audio in the second Period
		}},
		{name: "rep_missing_in_period unknown period_id", want: CodeRepMissingInPeriod, setup: clear,
			sel: Selection{VideoRep: "v", AudioReps: []string{"a"}, PeriodID: "zz"}},
		{name: "codec_params_differ", want: CodeCodecParamsDiffer, sel: sel("v", "a"), setup: func(t *testing.T, dir string) {
			clear(t, dir)
			seed(t, dir, "c", "q", "clear", videoRep, audioRep)
			patchFile(t, loc(dir, "c", "q", videoRep).InitPath(), "avc1", "avc3")
		}},
		{name: "passthrough_encrypted", want: CodePassthroughEncrypted, sel: sel("v", "a"), setup: cenc},
		{name: "missing_key", want: CodeMissingKey, sel: sel("v", "a"), setup: cenc, view: func(v *View) { v.DecryptMode = true }},
		{name: "hls_cenc", want: CodeHLSCENC, sel: sel("v", "a"), setup: cenc, view: func(v *View) { v.IsHLS = true }},
		{name: "unsupported_scheme", want: CodeUnsupportedScheme, sel: sel("v"), setup: func(t *testing.T, dir string) {
			seed(t, dir, "c", "p", "cbcs", videoRep, audioRep)
			patchFile(t, loc(dir, "c", "p", videoRep).InitPath(), "cbcs", "cbc1")
		}},
		{name: "discontinuity_mismatch", want: CodeDiscontinuityMismatch, sel: sel("v", "a"), setup: func(t *testing.T, dir string) {
			clear(t, dir)
			// Only the video marks a discontinuity before segment 3.
			l := loc(dir, "c", "p", videoRep)
			if err := l.AppendRecord(store.SegmentMeta{SegNo: 3, Discontinuity: true}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "disk_insufficient", want: CodeDiskInsufficient, sel: sel("v", "a"), setup: clear, view: func(v *View) {
			v.Free = func() (uint64, error) { return 1024, nil }
		}},
		{name: "holes", want: CodeHoles, sel: sel("v", "a"), setup: func(t *testing.T, dir string) {
			clear(t, dir)
			os.Remove(loc(dir, "c", "p", audioRep).SegmentPath(2, store.ExtFMP4))
		}},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			var v View
			if c.rawView != nil {
				v = *c.rawView
			} else {
				c.setup(t, dir)
				v = vodView(t, dir, "c")
			}
			if c.view != nil {
				c.view(&v)
			}
			p := Inspect(v, c.sel)
			if p.Eligible || !hasCode(p.Reasons, c.want) {
				t.Fatalf("reasons = %v, want %s", codes(p.Reasons), c.want)
			}
			if c.want != CodeHoles && p.Overridable {
				t.Fatalf("only %s may be overridden", CodeHoles)
			}
			if _, err := p.Tracks(); err == nil {
				t.Fatal("an ineligible preflight must not build tracks")
			}
		})
	}
}

func TestInspectDiscontinuitiesAlignedByOrdinal(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, "c", "p", "clear", videoRep, audioRep)
	for _, r := range []fixRep{videoRep, audioRep} {
		if err := loc(dir, "c", "p", r).AppendRecord(store.SegmentMeta{SegNo: 3, Discontinuity: true}); err != nil {
			t.Fatal(err)
		}
	}
	p := Inspect(vodView(t, dir, "c"), sel("v", "a"))
	if !p.Eligible {
		t.Fatalf("matching discontinuities must export: %v", codes(p.Reasons))
	}
	tracks, err := p.Tracks()
	if err != nil {
		t.Fatal(err)
	}
	for i, tr := range tracks {
		stretches := map[int]int{}
		for _, s := range tr.Segments() {
			stretches[s.Stretch]++
		}
		if len(stretches) != 2 || stretches[0] != 2 {
			t.Fatalf("track %d stretches = %v, want a seam before segment 3", i, stretches)
		}
	}
}

func TestInspectPeriodSelection(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, "c", "p", "clear", videoRep, audioRep)
	seed(t, dir, "c", "q", "clear", videoRep, audioRep)
	v := vodView(t, dir, "c")
	v.DocOrder = []string{"p", "q"}
	all := Inspect(v, sel("v", "a"))
	one := Inspect(v, Selection{VideoRep: "v", AudioReps: []string{"a"}, PeriodID: "q"})
	if !all.Eligible || !one.Eligible {
		t.Fatalf("%v %v", codes(all.Reasons), codes(one.Reasons))
	}
	if one.EstimatedBytes*2 != all.EstimatedBytes {
		t.Fatalf("one period = %d, all = %d", one.EstimatedBytes, all.EstimatedBytes)
	}
	if !slices.Equal(all.Periods, []string{"p", "q"}) {
		t.Fatalf("periods = %v", all.Periods)
	}
}

// A Period where the chosen video Representation is absent must block an
// Export of the whole channel instead of being left out of the file.
func TestInspectVideoMissingInAMiddlePeriodBlocks(t *testing.T) {
	dir := t.TempDir()
	v2 := fixRep{"v2", "video", "0", "video/avc1"}
	a2 := fixRep{"a2", "audio", "1", "audio/und/mp4a.40.2"}
	seed(t, dir, "c", "p1", "clear", videoRep, audioRep)
	seed(t, dir, "c", "p2", "clear", v2, a2)
	seed(t, dir, "c", "p3", "clear", videoRep, audioRep)
	v := vodView(t, dir, "c")
	v.DocOrder = []string{"p1", "p2", "p3"}

	p := Inspect(v, sel("v", "a"))
	if p.Eligible {
		t.Fatalf("eligible although p2 lacks v and a: periods=%v", p.Periods)
	}
	var missing []Reason
	for _, r := range p.Reasons {
		if r.Code == CodeRepMissingInPeriod {
			missing = append(missing, r)
		}
	}
	if len(missing) != 2 || missing[0].PeriodID != "p2" || missing[0].RepID != "v" ||
		missing[1].PeriodID != "p2" || missing[1].RepID != "a" {
		t.Fatalf("reasons = %+v", p.Reasons)
	}

	// Exporting the one Period that has them is allowed.
	one := Inspect(v, Selection{VideoRep: "v", AudioReps: []string{"a"}, PeriodID: "p3"})
	if !one.Eligible {
		t.Fatalf("single Period: %+v", one.Reasons)
	}
}

func TestInspectAudioMissingInAPeriodBlocks(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, "c", "p1", "clear", videoRep, audioRep)
	seed(t, dir, "c", "p2", "clear", videoRep)
	v := vodView(t, dir, "c")
	v.DocOrder = []string{"p1", "p2"}
	p := Inspect(v, sel("v", "a"))
	if p.Eligible || len(p.Reasons) != 1 || p.Reasons[0].Code != CodeRepMissingInPeriod ||
		p.Reasons[0].RepID != "a" || p.Reasons[0].PeriodID != "p2" {
		t.Fatalf("reasons = %+v", p.Reasons)
	}
}

// A Period directory that holds no Representation is not a Period of the
// channel: the VOD index has nothing for it.
func TestInspectEmptyPeriodDirectoryIsNotAPeriod(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, "c", "p1", "clear", videoRep, audioRep)
	seed(t, dir, "c", "p2", "clear", videoRep, audioRep)
	if err := os.MkdirAll(filepath.Join(dir, "c", "p0"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := Inspect(vodView(t, dir, "c"), sel("v", "a"))
	if !p.Eligible {
		t.Fatalf("reasons = %+v", p.Reasons)
	}
}

// A WebVTT file on disk with no sidecar record has no place in time: the VOD
// rebuild leaves it out, and the key and IV a record would carry are unknown.
// The probe for a gap must treat it as missing, as it does an MPEG-TS file.
func TestInspectUnrecordedWebVTTIsAHole(t *testing.T) {
	dir := t.TempDir()
	rep := fixRep{"s", "text", "2", "text/s"}
	l := loc(dir, "c", "p", rep)
	for n := uint64(1); n <= 3; n++ {
		if _, err := l.WriteSegment(n, store.ExtVTT, []byte("WEBVTT\n")); err != nil {
			t.Fatal(err)
		}
	}
	ci := index.NewChannelIndex(index.PublishImmediately, index.Retention{})
	ref := index.RepRef{PeriodID: "p", ASID: "2", RepID: "s", MediaType: "text"}
	var states []index.SegmentState
	for _, n := range []uint64{1, 3} {
		states = append(states, index.SegmentState{SegNo: n, Path: l.SegmentPath(n, store.ExtVTT), StartPTS: int64(n) * 90000, EndPTS: int64(n+1) * 90000, Timescale: 90000})
	}
	indextest.Publish(t, ci, indextest.Segs(ref, states...)...)

	in := newInspection(View{Running: true, VOD: true, Index: ci})
	rd := in.reps["s"]
	if rd == nil || len(rd.periods) != 1 {
		t.Fatalf("inspection of the text representation = %+v", rd)
	}
	rp := rd.periods[0]
	if !slices.Equal(rp.holes, []Range{{2, 2}}) {
		t.Errorf("holes = %v, want [{2 2}]: an unrecorded WebVTT file is not a stored segment", rp.holes)
	}
	if len(rp.segs) != 2 {
		t.Errorf("segments = %d, want the 2 the index knows", len(rp.segs))
	}
}

// A WebVTT Representation is subtitles: choosing it is refused as an
// unsupported codec, not diagnosed as a broken MPEG-TS or fMP4 Representation.
func TestInspectWebVTTRepresentationIsText(t *testing.T) {
	dir := t.TempDir()
	rep := fixRep{"s", "text", "2", "text/s"}
	l := loc(dir, "c", "p", rep)
	ci := index.NewChannelIndex(index.PublishImmediately, index.Retention{})
	ref := index.RepRef{PeriodID: "p", ASID: "2", RepID: "s", MediaType: "text"}
	var states []index.SegmentState
	for n := uint64(1); n <= 2; n++ {
		if _, err := l.WriteSegment(n, store.ExtVTT, []byte("WEBVTT\n")); err != nil {
			t.Fatal(err)
		}
		states = append(states, index.SegmentState{SegNo: n, Path: l.SegmentPath(n, store.ExtVTT), StartPTS: int64(n) * 90000, EndPTS: int64(n+1) * 90000, Timescale: 90000})
	}
	indextest.Publish(t, ci, indextest.Segs(ref, states...)...)

	p := Inspect(View{Running: true, VOD: true, Index: ci}, Selection{})
	if len(p.Options) != 1 {
		t.Fatalf("options = %+v, want the one subtitle Representation", p.Options)
	}
	o := p.Options[0]
	if o.RepID != "s" || o.Format != "text" || o.Kind != "text" || o.Selectable {
		t.Fatalf("option = %+v, want s as an unselectable text Representation of kind text", o)
	}
	if o.Problem == nil || o.Problem.Code != CodeUnsupportedCodec || o.Problem.Detail != "subtitle Representations are not exported" {
		t.Fatalf("problem = %+v, want the subtitle refusal", o.Problem)
	}
}

// An init is encrypted because of what its boxes say, not because its bytes
// contain a protected-entry name: a clear init whose handler name happens to
// spell "encv" is clear.
func TestInspectClearInitWithEncvInItsBytesIsClear(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, "c", "p", "clear", videoRep, audioRep)
	patchFile(t, loc(dir, "c", "p", videoRep).InitPath(), "Bento4", "encv44")
	p := Inspect(vodView(t, dir, "c"), sel("v", "a"))
	if !p.Eligible {
		t.Fatalf("reasons = %+v", p.Reasons)
	}
	for _, o := range p.Options {
		if o.Encrypted {
			t.Fatalf("option %+v is reported encrypted", o)
		}
	}
}

// An option is selectable only when choosing it can pass: its Problem is the
// first Reason Inspect gives for it, from whichever Period has it, not only
// from the first.
func TestOptionProblemAgreesWithReasons(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, "c", "p", "clear", videoRep, audioRep)
	seed(t, dir, "c", "q", "cenc", videoRep, audioRep)
	v := vodView(t, dir, "c")
	v.DocOrder = []string{"p", "q"}
	p := Inspect(v, sel("v", "a"))
	var first *Reason
	for i := range p.Reasons {
		if p.Reasons[i].RepID == "v" {
			first = &p.Reasons[i]
			break
		}
	}
	if first == nil || first.Code != CodePassthroughEncrypted {
		t.Fatalf("reasons = %+v, want %s for v first", p.Reasons, CodePassthroughEncrypted)
	}
	for _, o := range p.Options {
		if o.RepID != "v" {
			continue
		}
		if o.Selectable || o.Problem == nil || o.Problem.Code != first.Code {
			t.Fatalf("option v = selectable %v, problem %+v; want the Reason %s", o.Selectable, o.Problem, first.Code)
		}
		return
	}
	t.Fatal("no option v")
}

// An option is judged on the Periods the selection spans: a Period whose
// ciphertext would refuse the whole channel does not refuse an export of the
// clear one.
func TestOptionProblemOnlyJudgesThePeriodsInScope(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, "c", "p", "clear", videoRep, audioRep)
	seed(t, dir, "c", "q", "cenc", videoRep, audioRep)
	v := vodView(t, dir, "c")
	v.DocOrder = []string{"p", "q"}
	p := Inspect(v, Selection{VideoRep: "v", AudioReps: []string{"a"}, PeriodID: "p"})
	if !p.Eligible {
		t.Fatalf("reasons = %+v", p.Reasons)
	}
	for _, o := range p.Options {
		if !o.Selectable || o.Problem != nil {
			t.Errorf("option %s = selectable %v, problem %+v; Period p alone is clear", o.RepID, o.Selectable, o.Problem)
		}
	}
}

// withTimescale returns init with its first mdhd's timescale set to ts.
func withTimescale(t *testing.T, init []byte, ts uint32) []byte {
	t.Helper()
	at := bytes.Index(init, []byte("mdhd"))
	if at < 4 {
		t.Fatal("the init has no mdhd")
	}
	off := at + 16 // after type, version and flags, creation and modification times
	if init[at+4] == 1 {
		off = at + 24
	}
	out := slices.Clone(init)
	binary.BigEndian.PutUint32(out[off:], ts)
	return out
}

// A segment whose own init has another timescale, with no discontinuity
// before it, would change the clock inside a stretch: the muxer refuses
// that, so preflight must too.
func TestInspectRefusesATimescaleChangeInsideAPeriod(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, "c", "p", "clear", videoRep)
	l := loc(dir, "c", "p", videoRep)
	raw, err := os.ReadFile(l.InitPath())
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, "other-init.mp4")
	if err := os.WriteFile(other, withTimescale(t, raw, 90000), 0o644); err != nil {
		t.Fatal(err)
	}
	stored, err := l.Segments()
	if err != nil || len(stored) != 4 {
		t.Fatalf("stored segments = %d, %v", len(stored), err)
	}
	ref := index.RepRef{PeriodID: "p", ASID: videoRep.asID, RepID: videoRep.id, MediaType: videoRep.mediaType}
	var states []index.SegmentState
	for _, s := range stored {
		st := index.SegmentState{SegNo: s.SegNo, StartPTS: s.StartPTS, EndPTS: s.EndPTS, Timescale: s.Timescale, Path: s.Path, InitPath: s.InitPath}
		if s.SegNo >= 3 {
			st.InitPath = other
		}
		states = append(states, st)
	}
	ci := index.NewChannelIndex(index.PublishImmediately, index.Retention{})
	indextest.Publish(t, ci, indextest.Segs(ref, states...)...)

	p := Inspect(View{Running: true, VOD: true, Index: ci}, sel("v"))
	if p.Eligible {
		t.Fatal("eligible, want the timescale change inside the Period refused")
	}
	if len(p.Reasons) != 1 || p.Reasons[0].Code != CodeCodecParamsDiffer || p.Reasons[0].RepID != "v" {
		t.Fatalf("reasons = %+v, want one codec_params_differ for v", p.Reasons)
	}
	if !strings.Contains(p.Reasons[0].Detail, "inside a stretch") {
		t.Errorf("detail = %q, want it to name the change inside a stretch", p.Reasons[0].Detail)
	}
}

// Inspect judges an fMP4 Representation from its inits alone: preflight
// reads no media segment, however many distinct inits there are.
func TestInspectReadsNoFMP4SegmentFile(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, "c", "p", "clear", videoRep)
	seed(t, dir, "c", "q", "clear", videoRep)
	// A second init that differs in bytes but not in what the muxer needs.
	patchFile(t, loc(dir, "c", "q", videoRep).InitPath(), "Bento4", "Bento5")
	v := vodView(t, dir, "c")
	v.DocOrder = []string{"p", "q"}
	var segReads []string
	v.ReadFile = func(path string) ([]byte, error) {
		if filepath.Base(path) != store.InitFileName {
			segReads = append(segReads, path)
		}
		return os.ReadFile(path)
	}
	if p := Inspect(v, sel("v")); !p.Eligible {
		t.Fatalf("reasons = %+v", p.Reasons)
	}
	if len(segReads) != 0 {
		t.Fatalf("Inspect read %d segment files: %v", len(segReads), segReads)
	}
}
