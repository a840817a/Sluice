package mp4mux

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/a840817a/sluice/internal/mp4mux/mp4muxtest"
)

// muxedFixture packs the clear fixtures' video and audio into one muxed
// Representation: one init with a trak each, and segments 1-4 carrying both
// trafs. The audio has a fifth segment, which becomes an audio-only segment
// of the muxed set.
func muxedFixture(t testing.TB) (init []byte, segs [][]byte) {
	t.Helper()
	vi, vs := fixtureSegments(t, fixtureTracks[0])
	ai, as := fixtureSegments(t, fixtureTracks[1])
	init, err := mp4muxtest.MuxInits(vi, ai)
	if err != nil {
		t.Fatal(err)
	}
	for i := range as {
		var v []byte
		if i < len(vs) {
			v = vs[i]
		}
		seg, err := mp4muxtest.MuxSegments(v, as[i])
		if err != nil {
			t.Fatal(err)
		}
		segs = append(segs, seg)
	}
	return init, segs
}

func TestParseInitsMuxed(t *testing.T) {
	init, _ := muxedFixture(t)
	ins, err := ParseInits(init)
	if err != nil {
		t.Fatal(err)
	}
	if len(ins) != 2 || ins[0].Spec.Handler != "vide" || ins[1].Spec.Handler != "soun" ||
		ins[0].TrackID != 1 || ins[1].TrackID != 2 || ins[0].Tracks != 2 || ins[1].Tracks != 2 {
		t.Fatalf("ParseInits = %+v / %+v", ins[0], ins[1])
	}
	for i, ft := range fixtureTracks {
		one, _ := fixtureSegments(t, ft)
		sep := oneInit(t, one)
		if ins[i].Trex != sep.Trex || ins[i].Spec.Timescale != sep.Spec.Timescale || !bytes.Equal(ins[i].Spec.Stsd, sep.Spec.Stsd) {
			t.Fatalf("track %d: trex %+v / timescale %d, separate %+v / %d", i, ins[i].Trex, ins[i].Spec.Timescale, sep.Trex, sep.Spec.Timescale)
		}
	}
	if ins[0].Spec.Width != 160 || ins[1].Spec.Width != 0 {
		t.Fatalf("video width %d, audio width %d", ins[0].Spec.Width, ins[1].Spec.Width)
	}
}

// parseFragment returns the fragment of the init's own track only, and an
// empty one for a track that the muxed segment does not carry.
func TestParseFragmentMuxed(t *testing.T) {
	init, segs := muxedFixture(t)
	ins, _ := ParseInits(init)
	vi, vs := fixtureSegments(t, fixtureTracks[0])
	ai, as := fixtureSegments(t, fixtureTracks[1])
	vin, ain := oneInit(t, vi), oneInit(t, ai)
	for n, seg := range segs {
		got := make([]Fragment, 2)
		var err error
		for r, in := range ins {
			if got[r], err = parseFragment(seg, in, true); err != nil {
				t.Fatalf("segment %d track %d: %v", n, r, err)
			}
		}
		wantA, err := parseFragment(as[n], ain, true)
		if err != nil {
			t.Fatal(err)
		}
		if n >= len(vs) {
			if len(got[0].Samples) != 0 {
				t.Fatalf("segment %d: %d video samples in an audio-only segment", n, len(got[0].Samples))
			}
		} else {
			wantV, err := parseFragment(vs[n], vin, true)
			if err != nil {
				t.Fatal(err)
			}
			sameFragment(t, n, "video", got[0], wantV)
		}
		sameFragment(t, n, "audio", got[1], wantA)
	}
}

func sameFragment(t *testing.T, n int, what string, got, want Fragment) {
	t.Helper()
	if got.BaseDTS != want.BaseDTS || len(got.Samples) != len(want.Samples) {
		t.Fatalf("segment %d %s: base %d with %d samples, want %d with %d", n, what, got.BaseDTS, len(got.Samples), want.BaseDTS, len(want.Samples))
	}
	for i, s := range got.Samples {
		w := want.Samples[i]
		if s.Size != w.Size || s.Dur != w.Dur || s.CTS != w.CTS || s.Sync != w.Sync ||
			!bytes.Equal(got.Data[s.Off:s.Off+int(s.Size)], want.Data[w.Off:w.Off+int(w.Size)]) {
			t.Fatalf("segment %d %s sample %d differs", n, what, i)
		}
	}
}

func muxedTracks(t testing.TB, roles []string, load func(seg int, payload bool)) ([]Track, [][]byte) {
	t.Helper()
	init, segs := muxedFixture(t)
	var fs []FMP4Segment
	for i, s := range segs {
		fs = append(fs, FMP4Segment{Load: func(ctx context.Context, payload bool) ([]byte, error) {
			if load != nil {
				load(i, payload)
			}
			return s, nil
		}})
	}
	trs, err := NewFMP4Tracks(init, fs, roles)
	if err != nil {
		t.Fatal(err)
	}
	return trs, segs
}

// The file muxed from a muxed Representation is byte for byte the file muxed
// from its two elementary streams read separately.
func TestMuxedEqualsSeparate(t *testing.T) {
	trs, _ := muxedTracks(t, []string{"vide", "soun"}, nil)
	got, _ := mux(t, trs...)
	want, _ := mux(t, fixtureTrackOf(t, fixtureTracks[0], nil), fixtureTrackOf(t, fixtureTracks[1], nil))
	if !bytes.Equal(got, want) {
		t.Fatalf("muxed output (%d bytes) differs from the separate one (%d bytes)", len(got), len(want))
	}
}

// Each segment is read with the init in force for it. From segment 2 on, a
// new init numbers the traks the other way round (audio 1, video 2), and the
// segments follow it; the output is still the file muxed from the two
// elementary streams read separately.
func TestMuxedInitChangeRenumbersTracks(t *testing.T) {
	vi, vs := fixtureSegments(t, fixtureTracks[0])
	ai, as := fixtureSegments(t, fixtureTracks[1])
	first, err := mp4muxtest.MuxInits(vi, ai)
	if err != nil {
		t.Fatal(err)
	}
	swapped, err := mp4muxtest.MuxInits(ai, vi)
	if err != nil {
		t.Fatal(err)
	}
	var fs []FMP4Segment
	for i := range as {
		var v []byte
		if i < len(vs) {
			v = vs[i]
		}
		fsg := FMP4Segment{}
		var seg []byte
		if i < 2 {
			seg, err = mp4muxtest.MuxSegments(v, as[i])
		} else {
			fsg.Init = swapped
			seg, err = mp4muxtest.MuxSegments(as[i], v)
		}
		if err != nil {
			t.Fatal(err)
		}
		fsg.Load = bytesLoader(seg)
		fs = append(fs, fsg)
	}
	trs, err := NewFMP4Tracks(first, fs, []string{"vide", "soun"})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := mux(t, trs...)
	want, _ := mux(t, fixtureTrackOf(t, fixtureTracks[0], nil), fixtureTrackOf(t, fixtureTracks[1], nil))
	if !bytes.Equal(got, want) {
		t.Fatalf("output across the init change (%d bytes) differs from the separate one (%d bytes)", len(got), len(want))
	}
}

// Load reads a segment against the init in force for it: a segment that
// follows an init numbering the traks the other way round yields the video
// fragment from the video trak and the audio fragment from the audio trak,
// while a segment before that init is still read with the first one.
func TestFMP4SourceLoadUsesInitInForce(t *testing.T) {
	vi, vs := fixtureSegments(t, fixtureTracks[0])
	ai, as := fixtureSegments(t, fixtureTracks[1])
	first, err := mp4muxtest.MuxInits(vi, ai)
	if err != nil {
		t.Fatal(err)
	}
	swapped, err := mp4muxtest.MuxInits(ai, vi)
	if err != nil {
		t.Fatal(err)
	}
	seg0, err := mp4muxtest.MuxSegments(vs[0], as[0])
	if err != nil {
		t.Fatal(err)
	}
	seg1, err := mp4muxtest.MuxSegments(as[1], vs[1])
	if err != nil {
		t.Fatal(err)
	}
	src, err := newFMP4Source(first, []FMP4Segment{
		{Load: bytesLoader(seg0)},
		{Init: swapped, Load: bytesLoader(seg1)},
	}, []string{"vide", "soun"})
	if err != nil {
		t.Fatal(err)
	}
	vin, ain := oneInit(t, vi), oneInit(t, ai)
	for n := range 2 {
		got, err := src.Load(context.Background(), n, true)
		if err != nil {
			t.Fatalf("Load(%d): %v", n, err)
		}
		wantV, err := parseFragment(vs[n], vin, true)
		if err != nil {
			t.Fatal(err)
		}
		wantA, err := parseFragment(as[n], ain, true)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 {
			t.Fatalf("Load(%d) returned %d fragments, want 2", n, len(got))
		}
		sameFragment(t, n, "video", got[0], wantV)
		sameFragment(t, n, "audio", got[1], wantA)
	}
}

// A role picks the first trak of its handler; others are not read.
func TestMuxedRoles(t *testing.T) {
	trs, _ := muxedTracks(t, []string{"soun"}, nil)
	data, _ := mux(t, trs...)
	f := readOut(t, data)
	if len(f.Tracks) != 1 || f.Tracks[0].Handler != "soun" {
		t.Fatalf("tracks = %+v", f.Tracks)
	}
	init, segs := muxedFixture(t)
	var fs []FMP4Segment
	for _, s := range segs {
		fs = append(fs, FMP4Segment{Load: bytesLoader(s)})
	}
	if _, err := NewFMP4Tracks(init, fs, []string{"vide", "sbtl"}); err == nil || !strings.Contains(err.Error(), `no "sbtl" track`) {
		t.Fatalf("a missing role = %v", err)
	}
	// A second audio trak is only taken when asked for.
	vi, _ := fixtureSegments(t, fixtureTracks[0])
	ai, _ := fixtureSegments(t, fixtureTracks[1])
	three, err := mp4muxtest.MuxInits(vi, ai, ai)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewFMP4Tracks(three, nil, []string{"vide", "soun"}); err != nil {
		t.Fatal(err)
	}
	ins, err := pick(three, []string{"vide", "soun", "soun"})
	if err != nil || ins[1].TrackID != 2 || ins[2].TrackID != 3 {
		t.Fatalf("pick = %+v, %v", ins, err)
	}
}

// Pass 2 loads each stored segment once for all the tracks that read it, and
// pass 1 at most once per track.
func TestGroupLoadsEachSegmentOnce(t *testing.T) {
	var mu sync.Mutex
	loads := map[int]map[bool]int{}
	trs, segs := muxedTracks(t, []string{"vide", "soun"}, func(seg int, payload bool) {
		mu.Lock()
		defer mu.Unlock()
		if loads[seg] == nil {
			loads[seg] = map[bool]int{}
		}
		loads[seg][payload]++
	})
	l, err := Plan(context.Background(), trs)
	if err != nil {
		t.Fatal(err)
	}
	for seg := range segs {
		if n := loads[seg][false]; n < 1 || n > len(trs) {
			t.Errorf("pass 1 loaded segment %d %d times", seg, n)
		}
		if loads[seg][true] != 0 {
			t.Errorf("pass 1 asked for the payload of segment %d", seg)
		}
	}
	var buf bytes.Buffer
	if _, err := l.WriteTo(context.Background(), &buf, nil); err != nil {
		t.Fatal(err)
	}
	for seg := range segs {
		if n := loads[seg][true]; n != 1 {
			t.Errorf("pass 2 loaded segment %d %d times, want 1", seg, n)
		}
	}
}

// The group never holds more than a segment per track, however long the
// Representation is.
func TestGroupKeepsOneSegmentPerTrack(t *testing.T) {
	trs, segs := muxedTracks(t, []string{"vide", "soun"}, nil)
	l, err := Plan(context.Background(), trs)
	if err != nil {
		t.Fatal(err)
	}
	g := trs[0].(*groupTrack).g
	if _, err := l.WriteTo(context.Background(), &bytes.Buffer{}, nil); err != nil {
		t.Fatal(err)
	}
	if len(segs) <= len(trs) || len(g.ents) > len(trs) {
		t.Fatalf("%d segments cached after %d segments with %d tracks", len(g.ents), len(segs), len(trs))
	}
}
