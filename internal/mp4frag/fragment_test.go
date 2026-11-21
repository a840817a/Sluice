package mp4frag

import (
	"errors"
	"strings"
	"testing"

	"github.com/a840817a/sluice/internal/mp4box"
	"github.com/a840817a/sluice/internal/mp4frag/mp4fragtest"
)

const (
	flagSync    = 0x02000000
	flagNonSync = 0x01010000
)

type (
	tsmp     = mp4fragtest.Sample
	trunSpec = mp4fragtest.Trun
	trafSpec = mp4fragtest.Traf
	moofSpec = mp4fragtest.Moof
)

// TestRead checks the samples Read gives track 1. Other tracks get the
// trex of their own entry in trexes.
func TestRead(t *testing.T) {
	other := func(size uint32) trafSpec {
		return trafSpec{ID: 2, TFDT: 0, Truns: []trunSpec{{Flags: 0x200, S: []tsmp{{Size: size}}}}}
	}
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
		others   map[uint32]Trex
		moofs    []moofSpec
		trexSize uint32
		want     []want
		fills    []byte // expected fill byte per sample
		errText  string
	}{
		{
			name: "trun fields beat tfhd and trex",
			trex: Trex{Duration: 1, Size: 1, Flags: flagNonSync},
			moofs: []moofSpec{{Trafs: []trafSpec{{ID: 1, TFDT: 100, Flags: 0x8 | 0x10 | 0x20, Dur: 2, Size: 2, SFlag: flagNonSync,
				Truns: []trunSpec{{Flags: 0x100 | 0x200 | 0x400, S: []tsmp{{Dur: 10, Size: 3, Flags: flagSync}, {Dur: 11, Size: 4, Flags: flagNonSync}}}}}}}},
			want:  []want{{3, 10, 0, true, 1}, {4, 11, 0, false, 1}},
			fills: []byte{1, 2},
		},
		{
			name: "tfhd defaults beat trex",
			trex: Trex{Duration: 9, Size: 9, Flags: flagNonSync},
			moofs: []moofSpec{{Trafs: []trafSpec{{ID: 1, TFDT: 100, Flags: 0x8 | 0x10 | 0x20, Dur: 5, Size: 4, SFlag: flagSync,
				Truns: []trunSpec{{S: []tsmp{{}, {}}}}}}}},
			want:  []want{{4, 5, 0, true, 1}, {4, 5, 0, true, 1}},
			fills: []byte{1, 2},
		},
		{
			name:     "trex is the last fallback",
			trex:     Trex{Duration: 7, Size: 6, Flags: flagSync, SampleDescriptionIndex: 2},
			trexSize: 6,
			moofs:    []moofSpec{{Trafs: []trafSpec{one(trunSpec{S: []tsmp{{}, {}, {}}})}}},
			want:     []want{{6, 7, 0, true, 2}, {6, 7, 0, true, 2}, {6, 7, 0, true, 2}},
			fills:    []byte{1, 2, 3},
		},
		{
			name: "first-sample flags beat tfhd, then tfhd applies",
			moofs: []moofSpec{{Trafs: []trafSpec{{ID: 1, TFDT: 100, Flags: 0x20, SFlag: flagNonSync,
				Truns: []trunSpec{{Flags: 0x100 | 0x200 | 0x4, First: flagSync, S: []tsmp{{Dur: 1, Size: 2}, {Dur: 1, Size: 2}, {Dur: 1, Size: 2}}}}}}}},
			want:  []want{{2, 1, 0, true, 1}, {2, 1, 0, false, 1}, {2, 1, 0, false, 1}},
			fills: []byte{1, 2, 3},
		},
		{
			name: "per-sample flags beat first-sample flags",
			moofs: []moofSpec{{Trafs: []trafSpec{one(trunSpec{Flags: 0x100 | 0x200 | 0x400 | 0x4, First: flagNonSync,
				S: []tsmp{{Dur: 1, Size: 2, Flags: flagSync}, {Dur: 1, Size: 2, Flags: flagNonSync}}})}}},
			want:  []want{{2, 1, 0, true, 1}, {2, 1, 0, false, 1}},
			fills: []byte{1, 2},
		},
		{
			name: "trex flags with first-sample flags",
			trex: Trex{Flags: flagNonSync},
			moofs: []moofSpec{{Trafs: []trafSpec{one(trunSpec{Flags: 0x100 | 0x200 | 0x4, First: flagSync,
				S: []tsmp{{Dur: 1, Size: 2}, {Dur: 1, Size: 2}}})}}},
			want:  []want{{2, 1, 0, true, 1}, {2, 1, 0, false, 1}},
			fills: []byte{1, 2},
		},
		{
			name: "composition offsets, unsigned and signed",
			moofs: []moofSpec{{Trafs: []trafSpec{one(
				trunSpec{Ver: 0, Flags: 0x100 | 0x200 | 0x800, S: []tsmp{{Dur: 1, Size: 1, CTS: 3}}},
				trunSpec{Ver: 1, Flags: 0x100 | 0x200 | 0x800, NoOffset: true, S: []tsmp{{Dur: 1, Size: 1, CTS: -2}}})}}},
			want:  []want{{1, 1, 3, true, 1}, {1, 1, -2, true, 1}},
			fills: []byte{1, 2},
		},
		{
			name: "sample description index from tfhd",
			trex: Trex{SampleDescriptionIndex: 1},
			moofs: []moofSpec{{Trafs: []trafSpec{{ID: 1, TFDT: 100, Flags: 0x2, SDI: 3,
				Truns: []trunSpec{{Flags: 0x100 | 0x200, S: []tsmp{{Dur: 1, Size: 1}}}}}}}},
			want:  []want{{1, 1, 0, true, 3}},
			fills: []byte{1},
		},
		{
			name: "explicit base_data_offset",
			moofs: []moofSpec{{Trafs: []trafSpec{other(5),
				{ID: 1, TFDT: 100, Flags: 0x1, Truns: []trunSpec{{Flags: 0x100 | 0x200, S: []tsmp{{Dur: 1, Size: 2}}}}}}}},
			want:  []want{{2, 1, 0, true, 1}},
			fills: []byte{2},
		},
		{
			name: "default-base-is-moof on a later traf",
			moofs: []moofSpec{{Trafs: []trafSpec{other(5),
				{ID: 1, TFDT: 100, Flags: 0x20000, Truns: []trunSpec{{Flags: 0x100 | 0x200, S: []tsmp{{Dur: 1, Size: 2}}}}}}}},
			want:  []want{{2, 1, 0, true, 1}},
			fills: []byte{2},
		},
		{
			name: "a later traf without either flag starts where the previous ended",
			moofs: []moofSpec{{Trafs: []trafSpec{other(5),
				{ID: 1, TFDT: 100, Truns: []trunSpec{{Flags: 0x100 | 0x200, S: []tsmp{{Dur: 1, Size: 2}}}}}}}},
			want:  []want{{2, 1, 0, true, 1}},
			fills: []byte{2},
		},
		{
			name: "a trun without data_offset continues the previous one",
			moofs: []moofSpec{{Trafs: []trafSpec{one(
				trunSpec{Flags: 0x100 | 0x200, S: []tsmp{{Dur: 1, Size: 2}, {Dur: 1, Size: 3}}},
				trunSpec{Flags: 0x100 | 0x200, NoOffset: true, S: []tsmp{{Dur: 1, Size: 2}, {Dur: 1, Size: 1}}})}}},
			want:  []want{{2, 1, 0, true, 1}, {3, 1, 0, true, 1}, {2, 1, 0, true, 1}, {1, 1, 0, true, 1}},
			fills: []byte{1, 2, 3, 4},
		},
		{
			name:    "a sample count larger than the segment",
			moofs:   []moofSpec{{Trafs: []trafSpec{one(trunSpec{S: make([]tsmp, 4096)})}}},
			errText: "trun sample count 4096 runs past the box",
		},
		{
			name: "an implicit base after another track sized by its own trex",
			// Track 2's samples take their size from track 2's trex; track
			// 1's trex would place track 1's data elsewhere.
			trex:     Trex{Size: 1},
			others:   map[uint32]Trex{2: {Size: 5}},
			trexSize: 5,
			moofs: []moofSpec{{Trafs: []trafSpec{{ID: 2, TFDT: 0, Truns: []trunSpec{{S: []tsmp{{}}}}},
				{ID: 1, TFDT: 100, Truns: []trunSpec{{Flags: 0x100 | 0x200, S: []tsmp{{Dur: 1, Size: 2}}}}}}}},
			want:  []want{{2, 1, 0, true, 1}},
			fills: []byte{2},
		},
		{
			name: "a duration-is-empty traf still moves the implicit base",
			moofs: []moofSpec{{Trafs: []trafSpec{{ID: 2, TFDT: 0, Flags: 0x10000, Truns: []trunSpec{{Flags: 0x200, S: []tsmp{{Size: 3}}}}},
				{ID: 1, TFDT: 100, Truns: []trunSpec{{Flags: 0x100 | 0x200, S: []tsmp{{Dur: 1, Size: 2}}}}}}}},
			want:  []want{{2, 1, 0, true, 1}},
			fills: []byte{2},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			seg := mp4fragtest.Segment(tc.moofs, tc.trexSize)
			s, err := Read(seg, func(id uint32) Trex {
				if id == 1 {
					return tc.trex
				}
				return tc.others[id]
			})
			if tc.errText != "" {
				if !errors.Is(err, mp4box.ErrMalformed) || !strings.Contains(err.Error(), tc.errText) {
					t.Fatalf("error %v, want malformed with %q", err, tc.errText)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var got []Sample
			var desc []uint32
			for _, m := range s.Moofs {
				for _, tr := range m.Trafs {
					if tr.TrackID != 1 {
						continue
					}
					for _, smp := range tr.Samples {
						got = append(got, smp)
						desc = append(desc, tr.SampleDescriptionIndex)
					}
				}
			}
			if len(got) != len(tc.want) {
				t.Fatalf("%d samples, want %d", len(got), len(tc.want))
			}
			for i, w := range tc.want {
				smp := got[i]
				g := want{smp.Size, smp.Dur, smp.CTS, smp.Flags&0x10000 == 0, desc[i]}
				if g != w {
					t.Errorf("sample %d = %+v, want %+v", i, g, w)
				}
				if !s.InMdat(smp.Off, int(smp.Size)) {
					t.Errorf("sample %d at %d (%d bytes) is outside mdat", i, smp.Off, smp.Size)
				}
				for _, b := range seg[smp.Off : smp.Off+int(smp.Size)] {
					if b != tc.fills[i] {
						t.Errorf("sample %d holds byte %d, want %d", i, b, tc.fills[i])
						break
					}
				}
			}
		})
	}
}
