package export

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/a840817a/sluice/internal/mp4mux"
	"github.com/a840817a/sluice/internal/mp4mux/mp4muxtest"
	"github.com/a840817a/sluice/internal/store"
)

// fixtureFiles returns a fixture Representation's init and segments.
func fixtureFiles(t *testing.T, variant string, rep fixRep) (init []byte, segs [][]byte) {
	t.Helper()
	src := filepath.Join(fixtures, variant, rep.dir)
	init, err := os.ReadFile(filepath.Join(src, "init.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(src, "seg-*.m4s"))
	for n := 1; n <= len(files); n++ {
		b, err := os.ReadFile(filepath.Join(src, fmt.Sprintf("seg-%d.m4s", n)))
		if err != nil {
			t.Fatal(err)
		}
		segs = append(segs, b)
	}
	return init, segs
}

// tamper returns a copy of a segment whose last byte differs: the last
// sample of its mdat, so it is told apart from the original by the samples.
func tamper(seg []byte) []byte {
	out := bytes.Clone(seg)
	out[len(out)-1] ^= 0xff
	return out
}

// muxedSource is the pieces of a muxed Representation: the fixture each trak
// comes from, in trak order, and whether a track's segments are tampered with.
type muxedSource struct {
	variants []string
	reps     []fixRep
	tampered []bool
}

// build returns the muxed init and segments. Segments 1-4 carry every track;
// the audio's fifth segment is an audio-only segment of the muxed set.
func (m muxedSource) build(t *testing.T) (init []byte, segs [][]byte) {
	t.Helper()
	var inits [][]byte
	var all [][][]byte
	for i, v := range m.variants {
		in, ss := fixtureFiles(t, v, m.reps[i])
		inits = append(inits, in)
		if i < len(m.tampered) && m.tampered[i] {
			for k := range ss {
				ss[k] = tamper(ss[k])
			}
		}
		all = append(all, ss)
	}
	init, err := mp4muxtest.MuxInits(inits...)
	if err != nil {
		t.Fatal(err)
	}
	for n := 0; n < len(all[1]); n++ {
		parts := make([][]byte, len(all))
		for i := range all {
			if n < len(all[i]) {
				parts[i] = all[i][n]
			}
		}
		seg, err := mp4muxtest.MuxSegments(parts...)
		if err != nil {
			t.Fatal(err)
		}
		segs = append(segs, seg)
	}
	return init, segs
}

// seedMuxed stores a muxed Representation as rep.
func seedMuxed(t *testing.T, dataDir, channel, period string, rep fixRep, m muxedSource) {
	t.Helper()
	init, segs := m.build(t)
	l := loc(dataDir, channel, period, rep)
	if err := os.MkdirAll(l.Dir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.InitPath(), init, 0o644); err != nil {
		t.Fatal(err)
	}
	for i, s := range segs {
		if err := os.WriteFile(l.SegmentPath(uint64(i+1), store.ExtFMP4), s, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

var clearMuxed = muxedSource{variants: []string{"clear", "clear"}, reps: []fixRep{videoRep, audioRep}}

func exportOK(t *testing.T, dir string, v View, s Selection) (*mp4muxtest.File, []byte) {
	t.Helper()
	j, data := runExport(t, dir, v, s)
	if j.State != StateCompleted {
		t.Fatalf("job = %+v %+v", j, j.Error)
	}
	f, err := mp4muxtest.Read(data)
	if err != nil {
		t.Fatal(err)
	}
	return f, data
}

// A muxed Representation is a video option that says it carries audio; the
// default selection takes it alone, and the file holds its video and its
// audio, sample for sample what the two clear sources hold.
func TestExportMuxedRepresentation(t *testing.T) {
	dir := t.TempDir()
	seedMuxed(t, dir, "c", "p", videoRep, clearMuxed)
	v := vodView(t, dir, "c")

	p := Inspect(v, Selection{})
	if !p.Eligible {
		t.Fatalf("reasons = %+v", p.Reasons)
	}
	o := p.Options[0]
	if o.Kind != "video" || !o.Muxed || o.AudioCodec != "mp4a" || o.Codec != "avc1" || !o.Selectable {
		t.Fatalf("option = %+v", o)
	}
	if len(p.Default.AudioReps) != 0 || p.Default.VideoRep != "v" {
		t.Fatalf("default = %+v", p.Default)
	}
	want := []IncludedTrack{{RepID: "v", Kind: "video", Codec: "avc1"}, {RepID: "v", Kind: "audio", Codec: "mp4a", Embedded: true}}
	if fmt.Sprint(p.Included) != fmt.Sprint(want) {
		t.Fatalf("included = %+v, want %+v", p.Included, want)
	}

	f, _ := exportOK(t, dir, v, sel("v"))
	if len(f.Tracks) != 2 || f.Tracks[0].Handler != "vide" || f.Tracks[1].Handler != "soun" {
		t.Fatalf("tracks = %+v", f.Tracks)
	}
	assertClearSamples(t, f.Tracks[0], videoRep, 1)
	assertClearSamples(t, f.Tracks[1], audioRep, 1)
}

// A separate audio Representation replaces the embedded audio.
func TestExportSeparateAudioReplacesEmbedded(t *testing.T) {
	dir := t.TempDir()
	m := clearMuxed
	m.tampered = []bool{false, true}
	seedMuxed(t, dir, "c", "p", videoRep, m)
	seed(t, dir, "c", "p", "clear", audioRep)
	v := vodView(t, dir, "c")

	// Without a choice the embedded audio, with its tampered last sample.
	f, _ := exportOK(t, dir, v, sel("v"))
	a := f.Tracks[1].Samples
	if last := a[len(a)-1].Data; last[len(last)-1] == clearTrack(t, audioRep).Samples[len(a)-1].Data[len(last)-1] {
		t.Fatal("the embedded audio is not the tampered one")
	}

	if d := Inspect(v, Selection{}).Default; d.VideoRep != "v" || len(d.AudioReps) != 0 {
		t.Fatalf("the default for a muxed video takes no separate audio: %+v", d)
	}
	p := Inspect(v, sel("v", "a"))
	want := []IncludedTrack{{RepID: "v", Kind: "video", Codec: "avc1"}, {RepID: "a", Kind: "audio", Codec: "mp4a"}}
	if !p.Eligible || fmt.Sprint(p.Included) != fmt.Sprint(want) {
		t.Fatalf("eligible %v, included = %+v, want %+v", p.Eligible, p.Included, want)
	}
	f, _ = exportOK(t, dir, v, sel("v", "a"))
	if len(f.Tracks) != 2 {
		t.Fatalf("%d tracks, want the video and the separate audio only", len(f.Tracks))
	}
	assertClearSamples(t, f.Tracks[0], videoRep, 1)
	assertClearSamples(t, f.Tracks[1], audioRep, 1)
}

// With several embedded audio tracks the first is taken, and a separate
// audio selection still replaces it.
func TestExportSecondEmbeddedAudioIsIgnored(t *testing.T) {
	dir := t.TempDir()
	seedMuxed(t, dir, "c", "p", videoRep, muxedSource{
		variants: []string{"clear", "clear", "clear"},
		reps:     []fixRep{videoRep, audioRep, audioRep},
		tampered: []bool{false, false, true},
	})
	v := vodView(t, dir, "c")
	p := Inspect(v, sel("v"))
	if !p.Eligible || len(p.Included) != 2 {
		t.Fatalf("eligible %v, included = %+v", p.Eligible, p.Included)
	}
	f, _ := exportOK(t, dir, v, sel("v"))
	if len(f.Tracks) != 2 {
		t.Fatalf("%d tracks, want 2", len(f.Tracks))
	}
	assertClearSamples(t, f.Tracks[0], videoRep, 1)
	assertClearSamples(t, f.Tracks[1], audioRep, 1)
}

// Pass 2 reads each stored segment once for all the tracks that come out of
// it; pass 1 at most once per track.
func TestMuxedSegmentsAreReadOncePerPass(t *testing.T) {
	dir := t.TempDir()
	seedMuxed(t, dir, "c", "p", videoRep, clearMuxed)
	v := vodView(t, dir, "c")
	var mu sync.Mutex
	opens := map[string]int{}
	v.ReadFile = func(path string) ([]byte, error) {
		mu.Lock()
		opens[path]++
		mu.Unlock()
		return os.ReadFile(path)
	}
	p := Inspect(v, sel("v"))
	if !p.Eligible {
		t.Fatalf("reasons = %+v", p.Reasons)
	}
	trs, err := p.Tracks()
	if err != nil || len(trs) != 2 {
		t.Fatalf("tracks: %d, %v", len(trs), err)
	}
	layout, err := mp4mux.Plan(context.Background(), trs)
	if err != nil {
		t.Fatal(err)
	}
	seg := func(n uint64) string { return loc(dir, "c", "p", videoRep).SegmentPath(n, store.ExtFMP4) }
	for n := uint64(1); n <= 5; n++ {
		if c := opens[seg(n)]; c < 1 || c > 2 {
			t.Errorf("pass 1 opened segment %d %d times", n, c)
		}
		opens[seg(n)] = 0
	}
	if _, err := layout.WriteTo(context.Background(), &bytes.Buffer{}, nil); err != nil {
		t.Fatal(err)
	}
	for n := uint64(1); n <= 5; n++ {
		if c := opens[seg(n)]; c != 1 {
			t.Errorf("pass 2 opened segment %d %d times, want 1", n, c)
		}
	}
}

// A muxed Representation whose clear video carries audio encrypted under its
// own key decrypts that one track on the way out.
func TestExportDecryptsOneEncryptedTrackOfAMuxedRepresentation(t *testing.T) {
	dir := t.TempDir()
	seedMuxed(t, dir, "c", "p", videoRep, muxedSource{variants: []string{"clear", "cenc"}, reps: []fixRep{videoRep, audioRep}})
	before := hashTree(t, dir)
	v := decryptView(vodView(t, dir, "c"), fixtureKeys(t))
	p := Inspect(v, sel("v"))
	if !p.Eligible || !p.Options[0].Encrypted || !p.Options[0].Muxed {
		t.Fatalf("eligible %v reasons %+v option %+v", p.Eligible, p.Reasons, p.Options[0])
	}
	f, data := exportOK(t, dir, v, sel("v"))
	assertClearSamples(t, f.Tracks[0], videoRep, 1)
	assertClearSamples(t, f.Tracks[1], audioRep, 1)
	assertNoProtection(t, data, f)
	if hashTree(t, dir) != before {
		t.Fatal("an export changed the stored files")
	}
	// The key is still needed: without it the audio cannot be read.
	if p := Inspect(decryptView(vodView(t, dir, "c"), nil), sel("v")); p.Eligible || !hasCode(p.Reasons, CodeMissingKey) {
		t.Fatalf("without keys: %v", codes(p.Reasons))
	}
}

// Two encrypted tracks in one init are refused, as the channel's own
// decryption refuses them.
func TestMuxedWithTwoEncryptedTracksIsRefused(t *testing.T) {
	dir := t.TempDir()
	seedMuxed(t, dir, "c", "p", videoRep, muxedSource{variants: []string{"cenc", "cenc"}, reps: []fixRep{videoRep, audioRep}})
	v := decryptView(vodView(t, dir, "c"), fixtureKeys(t))
	p := Inspect(v, sel("v"))
	if p.Eligible || codes(p.Reasons)[0] != CodeUnsupportedScheme || p.Options[0].Selectable {
		t.Fatalf("eligible %v reasons %+v option %+v", p.Eligible, p.Reasons, p.Options[0])
	}
}

// A muxed Representation is not audio, and a later Period that loses the
// embedded audio cannot be joined to the first.
func TestMuxedSelectionChecks(t *testing.T) {
	dir := t.TempDir()
	seedMuxed(t, dir, "c", "p", videoRep, clearMuxed)
	seed(t, dir, "c", "q", "clear", videoRep) // video only in the second Period
	v := vodView(t, dir, "c")
	v.DocOrder = []string{"p", "q"}
	if p := Inspect(v, sel("v")); p.Eligible || !hasCode(p.Reasons, CodeCodecParamsDiffer) {
		t.Fatalf("a Period without the audio: %v", codes(p.Reasons))
	}
	// Choosing the video alone in the Period that has both is fine, and a
	// separate audio makes the second Period's missing audio irrelevant.
	one := sel("v")
	one.PeriodID = "p"
	if p := Inspect(v, one); !p.Eligible {
		t.Fatalf("one Period: %+v", p.Reasons)
	}
	seed(t, dir, "c", "p", "clear", audioRep)
	seed(t, dir, "c", "q", "clear", audioRep)
	v = vodView(t, dir, "c")
	v.DocOrder = []string{"p", "q"}
	if p := Inspect(v, sel("v", "a")); !p.Eligible {
		t.Fatalf("a separate audio replaces the embedded one in every Period: %+v", p.Reasons)
	}
	if p := Inspect(v, sel("v", "v")); !hasCode(p.Reasons, CodeRepUnknown) {
		t.Fatalf("a muxed Representation as audio: %v", codes(p.Reasons))
	}
}
