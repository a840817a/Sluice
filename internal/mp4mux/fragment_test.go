package mp4mux

import (
	"encoding/binary"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/a840817a/sluice/internal/cenc/cenctest"
)

const (
	flagSync    = 0x02000000
	flagNonSync = 0x01010000
)

func TestParseFragment(t *testing.T) {
	other := func(size uint32) trafSpec {
		return trafSpec{id: 2, tfdt: 0, truns: []trunSpec{{flags: 0x200, s: []tsmp{{size: size}}}}}
	}
	one := func(r ...trunSpec) trafSpec { return trafSpec{id: 1, tfdt: 100, truns: r} }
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
			name: "trun fields beat tfhd and trex",
			trex: Trex{Duration: 1, Size: 1, Flags: flagNonSync},
			moofs: []moofSpec{{trafs: []trafSpec{{id: 1, tfdt: 100, flags: 0x8 | 0x10 | 0x20, dur: 2, size: 2, sflag: flagNonSync,
				truns: []trunSpec{{flags: 0x100 | 0x200 | 0x400, s: []tsmp{{dur: 10, size: 3, flags: flagSync}, {dur: 11, size: 4, flags: flagNonSync}}}}}}}},
			want:    []want{{3, 10, 0, true, 1}, {4, 11, 0, false, 1}},
			fills:   []byte{1, 2},
			baseDTS: 100,
		},
		{
			name: "tfhd defaults beat trex",
			trex: Trex{Duration: 9, Size: 9, Flags: flagNonSync},
			moofs: []moofSpec{{trafs: []trafSpec{{id: 1, tfdt: 100, flags: 0x8 | 0x10 | 0x20, dur: 5, size: 4, sflag: flagSync,
				truns: []trunSpec{{s: []tsmp{{}, {}}}}}}}},
			want:    []want{{4, 5, 0, true, 1}, {4, 5, 0, true, 1}},
			fills:   []byte{1, 2},
			baseDTS: 100,
		},
		{
			name:     "trex is the last fallback",
			trex:     Trex{Duration: 7, Size: 6, Flags: flagSync, SampleDescriptionIndex: 2},
			trexSize: 6,
			moofs:    []moofSpec{{trafs: []trafSpec{one(trunSpec{s: []tsmp{{}, {}, {}}})}}},
			want:     []want{{6, 7, 0, true, 2}, {6, 7, 0, true, 2}, {6, 7, 0, true, 2}},
			fills:    []byte{1, 2, 3},
			baseDTS:  100,
		},
		{
			name: "first-sample flags beat tfhd, then tfhd applies",
			moofs: []moofSpec{{trafs: []trafSpec{{id: 1, tfdt: 100, flags: 0x20, sflag: flagNonSync,
				truns: []trunSpec{{flags: 0x100 | 0x200 | 0x4, first: flagSync, s: []tsmp{{dur: 1, size: 2}, {dur: 1, size: 2}, {dur: 1, size: 2}}}}}}}},
			want:    []want{{2, 1, 0, true, 1}, {2, 1, 0, false, 1}, {2, 1, 0, false, 1}},
			fills:   []byte{1, 2, 3},
			baseDTS: 100,
		},
		{
			name: "per-sample flags beat first-sample flags",
			moofs: []moofSpec{{trafs: []trafSpec{one(trunSpec{flags: 0x100 | 0x200 | 0x400 | 0x4, first: flagNonSync,
				s: []tsmp{{dur: 1, size: 2, flags: flagSync}, {dur: 1, size: 2, flags: flagNonSync}}})}}},
			want:    []want{{2, 1, 0, true, 1}, {2, 1, 0, false, 1}},
			fills:   []byte{1, 2},
			baseDTS: 100,
		},
		{
			name: "trex flags with first-sample flags",
			trex: Trex{Flags: flagNonSync},
			moofs: []moofSpec{{trafs: []trafSpec{one(trunSpec{flags: 0x100 | 0x200 | 0x4, first: flagSync,
				s: []tsmp{{dur: 1, size: 2}, {dur: 1, size: 2}}})}}},
			want:    []want{{2, 1, 0, true, 1}, {2, 1, 0, false, 1}},
			fills:   []byte{1, 2},
			baseDTS: 100,
		},
		{
			name: "composition offsets, unsigned and signed",
			moofs: []moofSpec{{trafs: []trafSpec{one(
				trunSpec{ver: 0, flags: 0x100 | 0x200 | 0x800, s: []tsmp{{dur: 1, size: 1, cts: 3}}},
				trunSpec{ver: 1, flags: 0x100 | 0x200 | 0x800, noOffset: true, s: []tsmp{{dur: 1, size: 1, cts: -2}}})}}},
			want:    []want{{1, 1, 3, true, 1}, {1, 1, -2, true, 1}},
			fills:   []byte{1, 2},
			baseDTS: 100,
		},
		{
			name: "sample description index from tfhd",
			trex: Trex{SampleDescriptionIndex: 1},
			moofs: []moofSpec{{trafs: []trafSpec{{id: 1, tfdt: 100, flags: 0x2, sdi: 3,
				truns: []trunSpec{{flags: 0x100 | 0x200, s: []tsmp{{dur: 1, size: 1}}}}}}}},
			want:    []want{{1, 1, 0, true, 3}},
			fills:   []byte{1},
			baseDTS: 100,
		},
		{
			name: "explicit base_data_offset",
			moofs: []moofSpec{{trafs: []trafSpec{other(5),
				{id: 1, tfdt: 100, flags: 0x1, truns: []trunSpec{{flags: 0x100 | 0x200, s: []tsmp{{dur: 1, size: 2}}}}}}}},
			want:    []want{{2, 1, 0, true, 1}},
			fills:   []byte{2},
			baseDTS: 100,
		},
		{
			name: "default-base-is-moof on a later traf",
			moofs: []moofSpec{{trafs: []trafSpec{other(5),
				{id: 1, tfdt: 100, flags: 0x20000, truns: []trunSpec{{flags: 0x100 | 0x200, s: []tsmp{{dur: 1, size: 2}}}}}}}},
			want:    []want{{2, 1, 0, true, 1}},
			fills:   []byte{2},
			baseDTS: 100,
		},
		{
			name: "a later traf without either flag starts where the previous ended",
			moofs: []moofSpec{{trafs: []trafSpec{other(5),
				{id: 1, tfdt: 100, truns: []trunSpec{{flags: 0x100 | 0x200, s: []tsmp{{dur: 1, size: 2}}}}}}}},
			want:    []want{{2, 1, 0, true, 1}},
			fills:   []byte{2},
			baseDTS: 100,
		},
		{
			name: "a trun without data_offset continues the previous one",
			moofs: []moofSpec{{trafs: []trafSpec{one(
				trunSpec{flags: 0x100 | 0x200, s: []tsmp{{dur: 1, size: 2}, {dur: 1, size: 3}}},
				trunSpec{flags: 0x100 | 0x200, noOffset: true, s: []tsmp{{dur: 1, size: 2}, {dur: 1, size: 1}}})}}},
			want:    []want{{2, 1, 0, true, 1}, {3, 1, 0, true, 1}, {2, 1, 0, true, 1}, {1, 1, 0, true, 1}},
			fills:   []byte{1, 2, 3, 4},
			baseDTS: 100,
		},
		{
			name: "two moofs in sequence",
			moofs: []moofSpec{
				{trafs: []trafSpec{{id: 1, tfdt: 100, truns: []trunSpec{{flags: 0x100 | 0x200, s: []tsmp{{dur: 10, size: 1}, {dur: 10, size: 1}}}}}}},
				{trafs: []trafSpec{{id: 1, tfdt: 120, truns: []trunSpec{{flags: 0x100 | 0x200, s: []tsmp{{dur: 10, size: 1}}}}}}},
			},
			want:    []want{{1, 10, 0, true, 1}, {1, 10, 0, true, 1}, {1, 10, 0, true, 1}},
			fills:   []byte{1, 2, 3},
			baseDTS: 100,
		},
		{
			name: "a gap between moofs lengthens the last sample",
			moofs: []moofSpec{
				{trafs: []trafSpec{{id: 1, tfdt: 100, truns: []trunSpec{{flags: 0x100 | 0x200, s: []tsmp{{dur: 10, size: 1}, {dur: 10, size: 1}}}}}}},
				{trafs: []trafSpec{{id: 1, tfdt: 125, truns: []trunSpec{{flags: 0x100 | 0x200, s: []tsmp{{dur: 10, size: 1}}}}}}},
			},
			want:    []want{{1, 10, 0, true, 1}, {1, 15, 0, true, 1}, {1, 10, 0, true, 1}},
			fills:   []byte{1, 2, 3},
			baseDTS: 100,
		},
		{
			name: "an overlap of less than a sample shortens the last sample",
			moofs: []moofSpec{
				{trafs: []trafSpec{{id: 1, tfdt: 100, truns: []trunSpec{{flags: 0x100 | 0x200, s: []tsmp{{dur: 10, size: 1}, {dur: 10, size: 1}}}}}}},
				{trafs: []trafSpec{{id: 1, tfdt: 115, truns: []trunSpec{{flags: 0x100 | 0x200, s: []tsmp{{dur: 10, size: 1}}}}}}},
			},
			want:    []want{{1, 10, 0, true, 1}, {1, 5, 0, true, 1}, {1, 10, 0, true, 1}},
			fills:   []byte{1, 2, 3},
			baseDTS: 100,
		},
		{
			name: "an overlap of more than a sample is a regression",
			moofs: []moofSpec{
				{trafs: []trafSpec{{id: 1, tfdt: 100, truns: []trunSpec{{flags: 0x100 | 0x200, s: []tsmp{{dur: 10, size: 1}, {dur: 10, size: 1}}}}}}},
				{trafs: []trafSpec{{id: 1, tfdt: 105, truns: []trunSpec{{flags: 0x100 | 0x200, s: []tsmp{{dur: 10, size: 1}}}}}}},
			},
			errCode: CodeTimelineRegression,
		},
		{
			name: "an empty fragment carries no samples",
			moofs: []moofSpec{
				{trafs: []trafSpec{{id: 1, tfdt: 50, flags: 0x10000 | 0x8, dur: 10}}},
				{trafs: []trafSpec{{id: 1, tfdt: 100, truns: []trunSpec{{flags: 0x100 | 0x200, s: []tsmp{{dur: 10, size: 1}}}}}}},
			},
			want:    []want{{1, 10, 0, true, 1}},
			fills:   []byte{1},
			baseDTS: 100,
		},
		{
			name: "boxes the output does not need are skipped",
			moofs: []moofSpec{{
				pre: [][]byte{cenctest.Box("styp", []byte("msdh\x00\x00\x00\x00")), cenctest.Box("sidx", make([]byte, 24)), cenctest.Box("emsg", make([]byte, 20)), cenctest.Box("free", []byte("pad"))},
				trafs: []trafSpec{{id: 1, tfdt: 100, truns: []trunSpec{{flags: 0x100 | 0x200, s: []tsmp{{dur: 10, size: 2}}}},
					extra: [][]byte{cenctest.Box("senc", make([]byte, 8)), cenctest.Box("saiz", make([]byte, 9)), cenctest.Box("saio", make([]byte, 12)),
						cenctest.Sgpd([]cenctest.Group{{}}), cenctest.Sbgp([]uint32{0}), cenctest.Box("uuid", make([]byte, 20)), cenctest.Box("free", nil)}}},
				post: [][]byte{cenctest.Box("free", []byte("tail"))},
			}},
			want:    []want{{2, 10, 0, true, 1}},
			fills:   []byte{1},
			baseDTS: 100,
		},
		{
			name:    "a track ID that differs in a single-track segment is accepted",
			moofs:   []moofSpec{{trafs: []trafSpec{{id: 7, tfdt: 100, truns: []trunSpec{{flags: 0x100 | 0x200, s: []tsmp{{dur: 10, size: 2}}}}}}}},
			want:    []want{{2, 10, 0, true, 1}},
			fills:   []byte{1},
			baseDTS: 100,
		},
		{
			name: "two foreign track IDs are ambiguous",
			moofs: []moofSpec{{trafs: []trafSpec{
				{id: 7, tfdt: 100, truns: []trunSpec{{flags: 0x100 | 0x200, s: []tsmp{{dur: 10, size: 2}}}}},
				{id: 8, tfdt: 100, truns: []trunSpec{{flags: 0x100 | 0x200, s: []tsmp{{dur: 10, size: 2}}}}}}}},
			errText: "no traf for track 1",
		},
		{
			name:    "a traf without tfdt",
			moofs:   []moofSpec{{trafs: []trafSpec{{id: 1, tfdt: -1, truns: []trunSpec{{flags: 0x100 | 0x200, s: []tsmp{{dur: 10, size: 2}}}}}}}},
			errText: "without tfdt",
		},
		{
			name:  "a 32-bit tfdt",
			moofs: []moofSpec{{trafs: []trafSpec{{id: 1, tfdt: 4000000000, tfdtV0: true, truns: []trunSpec{{flags: 0x100 | 0x200, s: []tsmp{{dur: 10, size: 2}}}}}}}},
			want:  []want{{2, 10, 0, true, 1}}, fills: []byte{1}, baseDTS: 4000000000,
		},
		{
			name:  "a sample that leaves its mdat",
			moofs: []moofSpec{{trafs: []trafSpec{one(trunSpec{flags: 0x100 | 0x200, s: []tsmp{{dur: 10, size: 4}}})}}},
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
			seg := buildSegment(tc.moofs, tc.trexSize)
			if tc.mutate != nil {
				seg = tc.mutate(seg)
			}
			tc.trex.SampleDescriptionIndex = max(tc.trex.SampleDescriptionIndex, 1)
			if tc.name == "trex is the last fallback" {
				tc.trex.SampleDescriptionIndex = 2
			}
			in := &Init{TrackID: 1, Trex: tc.trex}
			f, err := ParseFragment(seg, in, true)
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
	seg := buildSegment([]moofSpec{{trafs: []trafSpec{{id: 1, tfdt: 0, truns: []trunSpec{{flags: 0x100 | 0x200, s: []tsmp{{dur: 1, size: 2}}}}}}}}, 0)
	f, err := ParseFragment(seg, &Init{TrackID: 1}, false)
	if err != nil || f.Data != nil || len(f.Samples) != 1 {
		t.Fatalf("got %+v, %v", f, err)
	}
}
