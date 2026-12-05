package mp4mux

import (
	"bytes"
	"encoding/binary"
	"errors"
	"slices"
	"testing"

	"github.com/a840817a/sluice/internal/cenc/cenctest"
	"github.com/a840817a/sluice/internal/mp4mux/mp4muxtest"
)

// withTimescale returns a single-track init with its mdhd timescale set to ts.
func withTimescale(t testing.TB, init []byte, ts uint32) []byte {
	t.Helper()
	at := bytes.Index(init, []byte("mdhd"))
	if at < 4 || init[at+4] != 0 {
		t.Fatal("the init has no version 0 mdhd")
	}
	out := slices.Clone(init)
	binary.BigEndian.PutUint32(out[at+16:], ts)
	if got := oneInit(t, out).Spec.Timescale; got != ts {
		t.Fatalf("timescale %d, want %d", got, ts)
	}
	return out
}

// withMediaTime returns a single-track init with an edit list whose one
// edit starts at media time mt.
func withMediaTime(t testing.TB, init []byte, mt uint32) []byte {
	t.Helper()
	elst := slices.Concat(be32(0), be32(1), be32(0), be32(mt), be32(0x00010000))
	out, err := cenctest.Insert(init, []string{"moov", "trak"}, cenctest.Box("edts", cenctest.Box("elst", elst)))
	if err != nil {
		t.Fatal(err)
	}
	if got := oneInit(t, out).Spec.MediaTime; got != int64(mt) {
		t.Fatalf("media time %d, want %d", got, mt)
	}
	return out
}

// CheckInits refuses what Plan would refuse about the inits, from the inits
// alone. Every segment's Load is nil: calling it would panic.
func TestCheckInits(t *testing.T) {
	vi, _ := fixtureSegments(t, fixtureTracks[0])
	ai, _ := fixtureSegments(t, fixtureTracks[1])
	muxInits := func(inits ...[]byte) []byte {
		out, err := mp4muxtest.MuxInits(inits...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	av := muxInits(vi, ai)
	avv := muxInits(vi, ai, ai)
	avc3 := bytes.ReplaceAll(vi, []byte("avc1"), []byte("avc3"))
	ts90 := withTimescale(t, vi, 90000)
	edited := withMediaTime(t, vi, 1024)
	seg := func(stretch int, init []byte) FMP4Segment { return FMP4Segment{Stretch: stretch, Init: init} }
	video := []string{"vide"}
	tests := []struct {
		name  string
		init  []byte
		segs  []FMP4Segment
		roles []string
		bad   bool
	}{
		{"identical inits", vi, []FMP4Segment{seg(0, vi), seg(0, vi), seg(1, vi)}, video, false},
		{"a later init missing a role", av, []FMP4Segment{seg(0, nil), seg(1, vi)}, []string{"vide", "soun"}, true},
		{"repeated roles", avv, []FMP4Segment{seg(0, nil), seg(1, avv)}, []string{"vide", "soun", "soun"}, false},
		{"a later init missing a repeated role", avv, []FMP4Segment{seg(0, nil), seg(1, av)}, []string{"vide", "soun", "soun"}, true},
		{"stsd differs across a stretch", vi, []FMP4Segment{seg(0, nil), seg(1, avc3)}, video, true},
		{"timescale differs across a stretch", vi, []FMP4Segment{seg(0, nil), seg(1, ts90)}, video, false},
		{"media time differs across a stretch", vi, []FMP4Segment{seg(0, nil), seg(1, edited)}, video, false},
		{"timescale differs inside a stretch", vi, []FMP4Segment{seg(0, nil), seg(0, ts90)}, video, true},
		{"media time differs inside a stretch", vi, []FMP4Segment{seg(0, nil), seg(0, edited)}, video, true},
		{"timescale differs inside a later stretch", vi, []FMP4Segment{seg(0, nil), seg(1, ts90), seg(1, vi)}, video, true},
		{"nil segs with every role", av, nil, []string{"vide", "soun"}, false},
		{"nil segs with a missing role", vi, nil, []string{"vide", "soun"}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckInits(tc.init, tc.segs, tc.roles)
			var me *Error
			switch {
			case tc.bad && (!errors.As(err, &me) || me.Code != CodeCodecParamsDiffer):
				t.Fatalf("CheckInits = %v, want code %s", err, CodeCodecParamsDiffer)
			case !tc.bad && err != nil:
				t.Fatalf("CheckInits = %v", err)
			}
		})
	}
	if err := CheckInits([]byte("not an init"), nil, video); !errors.Is(err, ErrMalformed) {
		t.Fatalf("CheckInits of junk = %v, want malformed", err)
	}
}

func TestSampleEntry(t *testing.T) {
	vi, _ := fixtureSegments(t, fixtureTracks[0])
	ai, _ := fixtureSegments(t, fixtureTracks[1])
	tests := []struct {
		name string
		spec TrackSpec
		want string
	}{
		{"video", oneInit(t, vi).Spec, "avc1"},
		{"audio", oneInit(t, ai).Spec, "mp4a"},
		{"the first of two entries", TrackSpec{Stsd: stsdOf(sampleEntry("hvc1", visualFixedBytes(16, 16)), sampleEntry("avc1", visualFixedBytes(16, 16)))}, "hvc1"},
		{"no stsd", TrackSpec{}, ""},
		{"an stsd that declares more entries than it holds", TrackSpec{Stsd: cenctest.Box("stsd", slices.Concat(be32(0), be32(2), sampleEntry("avc1", visualFixedBytes(16, 16))))}, ""},
	}
	for _, tc := range tests {
		if got := tc.spec.SampleEntry(); got != tc.want {
			t.Errorf("%s: SampleEntry() = %q, want %q", tc.name, got, tc.want)
		}
	}
}
