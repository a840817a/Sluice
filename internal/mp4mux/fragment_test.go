package mp4mux

import (
	"encoding/binary"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/a840817a/sluice/internal/cenc/cenctest"
	"github.com/a840817a/sluice/internal/mp4frag/mp4fragtest"
)

type (
	tsmp     = mp4fragtest.Sample
	trunSpec = mp4fragtest.Trun
	trafSpec = mp4fragtest.Traf
	moofSpec = mp4fragtest.Moof
)

// TestParseFragment covers the timeline and the renumbering parseFragment
// builds from mp4frag's samples; where samples are is TestRead's, in
// mp4frag.
func TestParseFragment(t *testing.T) {
	one := func(r ...trunSpec) trafSpec { return trafSpec{ID: 1, TFDT: 100, Truns: r} }
	type want struct {
		size, dur uint32
		cts       int64
		sync      bool
		desc      uint32
	}
	tests := []struct {
		name     string
		trex     Trex
		trexID   uint32
		moofs    []moofSpec
		trexSize uint32
		want     []want
		fills    []byte // expected fill byte per sample
		baseDTS  int64
		errCode  string
		errText  string
		mutate   func([]byte) []byte
	}{
		{
			name: "two moofs in sequence",
			moofs: []moofSpec{
				{Trafs: []trafSpec{{ID: 1, TFDT: 100, Truns: []trunSpec{{Flags: 0x100 | 0x200, S: []tsmp{{Dur: 10, Size: 1}, {Dur: 10, Size: 1}}}}}}},
				{Trafs: []trafSpec{{ID: 1, TFDT: 120, Truns: []trunSpec{{Flags: 0x100 | 0x200, S: []tsmp{{Dur: 10, Size: 1}}}}}}},
			},
			want:    []want{{1, 10, 0, true, 1}, {1, 10, 0, true, 1}, {1, 10, 0, true, 1}},
			fills:   []byte{1, 2, 3},
			baseDTS: 100,
		},
		{
			name: "a gap between moofs lengthens the last sample",
			moofs: []moofSpec{
				{Trafs: []trafSpec{{ID: 1, TFDT: 100, Truns: []trunSpec{{Flags: 0x100 | 0x200, S: []tsmp{{Dur: 10, Size: 1}, {Dur: 10, Size: 1}}}}}}},
				{Trafs: []trafSpec{{ID: 1, TFDT: 125, Truns: []trunSpec{{Flags: 0x100 | 0x200, S: []tsmp{{Dur: 10, Size: 1}}}}}}},
			},
			want:    []want{{1, 10, 0, true, 1}, {1, 15, 0, true, 1}, {1, 10, 0, true, 1}},
			fills:   []byte{1, 2, 3},
			baseDTS: 100,
		},
		{
			name: "an overlap of less than a sample shortens the last sample",
			moofs: []moofSpec{
				{Trafs: []trafSpec{{ID: 1, TFDT: 100, Truns: []trunSpec{{Flags: 0x100 | 0x200, S: []tsmp{{Dur: 10, Size: 1}, {Dur: 10, Size: 1}}}}}}},
				{Trafs: []trafSpec{{ID: 1, TFDT: 115, Truns: []trunSpec{{Flags: 0x100 | 0x200, S: []tsmp{{Dur: 10, Size: 1}}}}}}},
			},
			want:    []want{{1, 10, 0, true, 1}, {1, 5, 0, true, 1}, {1, 10, 0, true, 1}},
			fills:   []byte{1, 2, 3},
			baseDTS: 100,
		},
		{
			name: "an overlap of more than a sample is a regression",
			moofs: []moofSpec{
				{Trafs: []trafSpec{{ID: 1, TFDT: 100, Truns: []trunSpec{{Flags: 0x100 | 0x200, S: []tsmp{{Dur: 10, Size: 1}, {Dur: 10, Size: 1}}}}}}},
				{Trafs: []trafSpec{{ID: 1, TFDT: 105, Truns: []trunSpec{{Flags: 0x100 | 0x200, S: []tsmp{{Dur: 10, Size: 1}}}}}}},
			},
			errCode: CodeTimelineRegression,
		},
		{
			name: "an empty fragment carries no samples",
			moofs: []moofSpec{
				{Trafs: []trafSpec{{ID: 1, TFDT: 50, Flags: 0x10000 | 0x8, Dur: 10}}},
				{Trafs: []trafSpec{{ID: 1, TFDT: 100, Truns: []trunSpec{{Flags: 0x100 | 0x200, S: []tsmp{{Dur: 10, Size: 1}}}}}}},
			},
			want:    []want{{1, 10, 0, true, 1}},
			fills:   []byte{1},
			baseDTS: 100,
		},
		{
			name: "boxes the output does not need are skipped",
			moofs: []moofSpec{{
				Pre: [][]byte{cenctest.Box("styp", []byte("msdh\x00\x00\x00\x00")), cenctest.Box("sidx", make([]byte, 24)), cenctest.Box("emsg", make([]byte, 20)), cenctest.Box("free", []byte("pad"))},
				Trafs: []trafSpec{{ID: 1, TFDT: 100, Truns: []trunSpec{{Flags: 0x100 | 0x200, S: []tsmp{{Dur: 10, Size: 2}}}},
					Extra: [][]byte{cenctest.Box("senc", make([]byte, 8)), cenctest.Box("saiz", make([]byte, 9)), cenctest.Box("saio", make([]byte, 12)),
						cenctest.Sgpd([]cenctest.Group{{}}), cenctest.Sbgp([]uint32{0}), cenctest.Box("uuid", make([]byte, 20)), cenctest.Box("free", nil)}}},
				Post: [][]byte{cenctest.Box("free", []byte("tail"))},
			}},
			want:    []want{{2, 10, 0, true, 1}},
			fills:   []byte{1},
			baseDTS: 100,
		},
		{
			name:    "a track ID that differs in a single-track segment is accepted",
			moofs:   []moofSpec{{Trafs: []trafSpec{{ID: 7, TFDT: 100, Truns: []trunSpec{{Flags: 0x100 | 0x200, S: []tsmp{{Dur: 10, Size: 2}}}}}}}},
			want:    []want{{2, 10, 0, true, 1}},
			fills:   []byte{1},
			baseDTS: 100,
		},
		{
			name: "two foreign track IDs are ambiguous",
			moofs: []moofSpec{{Trafs: []trafSpec{
				{ID: 7, TFDT: 100, Truns: []trunSpec{{Flags: 0x100 | 0x200, S: []tsmp{{Dur: 10, Size: 2}}}}},
				{ID: 8, TFDT: 100, Truns: []trunSpec{{Flags: 0x100 | 0x200, S: []tsmp{{Dur: 10, Size: 2}}}}}}}},
			errText: "no traf for track 1",
		},
		{
			name:    "a traf without tfdt",
			moofs:   []moofSpec{{Trafs: []trafSpec{{ID: 1, TFDT: -1, Truns: []trunSpec{{Flags: 0x100 | 0x200, S: []tsmp{{Dur: 10, Size: 2}}}}}}}},
			errText: "without tfdt",
		},
		{
			name:  "a 32-bit tfdt",
			moofs: []moofSpec{{Trafs: []trafSpec{{ID: 1, TFDT: 4000000000, TFDTV0: true, Truns: []trunSpec{{Flags: 0x100 | 0x200, S: []tsmp{{Dur: 10, Size: 2}}}}}}}},
			want:  []want{{2, 10, 0, true, 1}}, fills: []byte{1}, baseDTS: 4000000000,
		},
		{
			name:  "a sample that leaves its mdat",
			moofs: []moofSpec{{Trafs: []trafSpec{one(trunSpec{Flags: 0x100 | 0x200, S: []tsmp{{Dur: 10, Size: 4}}})}}},
			mutate: func(seg []byte) []byte {
				// Shrink the mdat by two bytes and give them to a free box.
				i := slices.Index(seg, 'm') // "mdat" type
				for string(seg[i:i+4]) != "mdat" {
					i += slices.Index(seg[i+1:], 'm') + 1
				}
				binary.BigEndian.PutUint32(seg[i-4:], binary.BigEndian.Uint32(seg[i-4:])-2)
				return append(seg[:len(seg)-2:len(seg)-2], cenctest.Box("free", []byte("xx"))...)
			},
			errText: "outside mdat",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			seg := mp4fragtest.Segment(tc.moofs, tc.trexSize)
			if tc.mutate != nil {
				seg = tc.mutate(seg)
			}
			tc.trex.SampleDescriptionIndex = max(tc.trex.SampleDescriptionIndex, 1)
			in := &Init{TrackID: 1, Trex: tc.trex}
			f, err := parseFragment(seg, in, true)
			if tc.errCode != "" || tc.errText != "" {
				if err == nil {
					t.Fatalf("no error, want %q%q", tc.errCode, tc.errText)
				}
				var me *Error
				if tc.errCode != "" && (!errors.As(err, &me) || me.Code != tc.errCode) {
					t.Errorf("error %v, want code %s", err, tc.errCode)
				}
				if tc.errText != "" && !strings.Contains(err.Error(), tc.errText) {
					t.Errorf("error %q, want text %q", err, tc.errText)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if f.BaseDTS != tc.baseDTS {
				t.Errorf("BaseDTS %d, want %d", f.BaseDTS, tc.baseDTS)
			}
			if len(f.Samples) != len(tc.want) {
				t.Fatalf("%d samples, want %d", len(f.Samples), len(tc.want))
			}
			for i, w := range tc.want {
				s := f.Samples[i]
				got := want{s.Size, s.Dur, s.CTS, s.Sync, s.Desc}
				if got != w {
					t.Errorf("sample %d = %+v, want %+v", i, got, w)
				}
				if i < len(tc.fills) {
					for _, b := range f.Data[s.Off : s.Off+int(s.Size)] {
						if b != tc.fills[i] {
							t.Errorf("sample %d holds byte %d, want %d", i, b, tc.fills[i])
							break
						}
					}
				}
			}
		})
	}
}

func TestParseFragmentWithoutData(t *testing.T) {
	seg := mp4fragtest.Segment([]moofSpec{{Trafs: []trafSpec{{ID: 1, TFDT: 0, Truns: []trunSpec{{Flags: 0x100 | 0x200, S: []tsmp{{Dur: 1, Size: 2}}}}}}}}, 0)
	f, err := parseFragment(seg, &Init{TrackID: 1}, false)
	if err != nil || f.Data != nil || len(f.Samples) != 1 {
		t.Fatalf("got %+v, %v", f, err)
	}
}

// A traf of track 1 that follows a traf of track 2 starts where track 2's
// data ends, and track 2's sample sizes come from track 2's own trex.
func TestParseFragmentImplicitBaseAfterAnotherTracksTrex(t *testing.T) {
	seg := mp4fragtest.Segment([]moofSpec{{Trafs: []trafSpec{
		{ID: 2, TFDT: 0, Truns: []trunSpec{{S: []tsmp{{}}}}},
		{ID: 1, TFDT: 100, Truns: []trunSpec{{Flags: 0x100 | 0x200, S: []tsmp{{Dur: 1, Size: 2}}}}},
	}}}, 5)
	f, err := parseFragment(seg, &Init{TrackID: 1, Tracks: 2, trexes: map[uint32]Trex{2: {Size: 5}}}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Samples) != 1 {
		t.Fatalf("%d samples, want 1", len(f.Samples))
	}
	s := f.Samples[0]
	if got := f.Data[s.Off : s.Off+int(s.Size)]; !slices.Equal(got, []byte{2, 2}) {
		t.Errorf("sample holds %v, want [2 2]", got)
	}
}

func TestParseInitsKeepsEveryTracksTrex(t *testing.T) {
	init, _ := muxedFixture(t)
	ins, err := ParseInits(init)
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range ins {
		for _, other := range ins {
			if _, ok := in.trexes[other.TrackID]; !ok {
				t.Errorf("Init of track %d has no trex for track %d: %v", in.TrackID, other.TrackID, in.trexes)
			}
		}
	}
}
