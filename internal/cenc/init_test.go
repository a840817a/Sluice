package cenc

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/a840817a/sluice/internal/cenc/cenctest"
	"github.com/a840817a/sluice/internal/mp4frag"
	"github.com/a840817a/sluice/internal/validate"
)

func TestReadInitProtection(t *testing.T) {
	tests := []struct {
		variant string
		track   fixtureTrack
		ivSize  uint8
		constIV int
		crypt   uint8
		skip    uint8
	}{
		{variant: SchemeCENC, track: fixtureTracks[0], ivSize: 16},
		{variant: SchemeCENC, track: fixtureTracks[1], ivSize: 16},
		{variant: SchemeCBCS, track: fixtureTracks[0], constIV: 16, crypt: 1, skip: 9},
		{variant: SchemeCBCS, track: fixtureTracks[1], constIV: 16},
	}
	for _, tt := range tests {
		t.Run(tt.variant+"/"+tt.track.name, func(t *testing.T) {
			tp := fixtureProtection(t, tt.variant, tt.track)
			if tp.Scheme != tt.variant || tp.KID.String() != tt.track.kid || tp.TrackID != tt.track.trackID ||
				tp.OriginalFormat != tt.track.format || !tp.IsProtected {
				t.Errorf("got scheme %q kid %s track %d format %q protected %v, want %q %s %d %q true",
					tp.Scheme, tp.KID, tp.TrackID, tp.OriginalFormat, tp.IsProtected,
					tt.variant, tt.track.kid, tt.track.trackID, tt.track.format)
			}
			if tp.PerSampleIVSize != tt.ivSize || len(tp.ConstantIV) != tt.constIV {
				t.Errorf("IV size %d, constant IV %d bytes; want %d, %d", tp.PerSampleIVSize, len(tp.ConstantIV), tt.ivSize, tt.constIV)
			}
			if tp.CryptBlocks != tt.crypt || tp.SkipBlocks != tt.skip {
				t.Errorf("pattern %d:%d, want %d:%d", tp.CryptBlocks, tp.SkipBlocks, tt.crypt, tt.skip)
			}
			if !slices.Equal(tp.ProtectedEntries, []uint32{1}) || tp.DefaultSampleDescriptionIndex != 1 {
				t.Errorf("protected entries %v, trex sdi %d; want [1], 1", tp.ProtectedEntries, tp.DefaultSampleDescriptionIndex)
			}

			// A later phase persists this; it must survive JSON intact and
			// show the KID as hex.
			b, err := json.Marshal(tp)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if !strings.Contains(string(b), `"kid":"`+tt.track.kid+`"`) {
				t.Errorf("JSON %s does not carry the KID as hex", b)
			}
			var back TrackProtection
			if err := json.Unmarshal(b, &back); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if !reflect.DeepEqual(back, tp) {
				t.Errorf("JSON round trip = %+v, want %+v", back, tp)
			}
		})
	}

	t.Run("clear init", func(t *testing.T) {
		for _, tr := range fixtureTracks {
			tps, err := ReadInitProtection(readFixture(t, "clear", tr.dir, "init.mp4"))
			if tps != nil || err != nil {
				t.Errorf("%s: got %v, %v; want nil, nil", tr.name, tps, err)
			}
		}
	})
}

func TestReadInitProtectionErrors(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(t *testing.T, init []byte)
		want   error
	}{
		{
			name: "cens scheme",
			mutate: func(t *testing.T, init []byte) {
				schm := findBox(t, init, "moov", "trak", "mdia", "minf", "stbl", "stsd", "encv", "sinf", "schm")
				copy(init[schm.Body+4:schm.Body+8], "cens")
			},
			want: ErrUnsupportedScheme,
		},
		{
			name: "cbc1 scheme",
			mutate: func(t *testing.T, init []byte) {
				schm := findBox(t, init, "moov", "trak", "mdia", "minf", "stbl", "stsd", "encv", "sinf", "schm")
				copy(init[schm.Body+4:schm.Body+8], "cbc1")
			},
			want: ErrUnsupportedScheme,
		},
		{
			name: "malformed seig sample group in stbl",
			mutate: func(t *testing.T, init []byte) {
				// stts is an empty full box: version, flags, entry_count.
				// Retyped, its entry_count becomes the grouping type.
				stts := findBox(t, init, "moov", "trak", "mdia", "minf", "stbl", "stts")
				putType(init, stts, "sgpd")
				copy(init[stts.Body+4:stts.Body+8], "seig")
			},
			want: ErrUnsupportedScheme,
		},
		{
			name: "invalid tenc IV size",
			mutate: func(t *testing.T, init []byte) {
				tenc := findBox(t, init, "moov", "trak", "mdia", "minf", "stbl", "stsd", "encv", "sinf", "schi", "tenc")
				init[tenc.Body+7] = 12 // default_Per_Sample_IV_Size
			},
			want: ErrMalformed,
		},
		{
			name: "box overruns moov",
			mutate: func(t *testing.T, init []byte) {
				trak := findBox(t, init, "moov", "trak")
				putU32(init, trak.Start, uint32(len(init)))
			},
			want: ErrMalformed,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			init := readFixture(t, SchemeCENC, fixtureTracks[0].dir, "init.mp4")
			tt.mutate(t, init)
			if _, err := ReadInitProtection(init); !errors.Is(err, tt.want) {
				t.Errorf("ReadInitProtection err = %v, want %v", err, tt.want)
			}
			if _, err := ClearInit(init); !errors.Is(err, tt.want) {
				t.Errorf("ClearInit err = %v, want %v", err, tt.want)
			}
		})
	}
}

// After ClearInit an init must look clear to a player: no encrypted sample
// entry, no sinf, no pssh, and the stsd the clear packaging would have had.
func TestClearInit(t *testing.T) {
	for _, variant := range encryptedVariants {
		for _, tr := range fixtureTracks {
			t.Run(variant+"/"+tr.name, func(t *testing.T) {
				enc := readFixture(t, variant, tr.dir, "init.mp4")
				clear := readFixture(t, "clear", tr.dir, "init.mp4")
				if !slices.Contains(boxTypes(t, enc), "pssh") {
					t.Fatal("fixture init has no pssh to drop")
				}

				out, err := ClearInit(enc)
				if err != nil {
					t.Fatalf("ClearInit: %v", err)
				}
				if err := validate.ValidateInit(out); err != nil {
					t.Errorf("ValidateInit: %v", err)
				}
				path := filepath.Join(t.TempDir(), "init.mp4")
				if err := os.WriteFile(path, out, 0o644); err != nil {
					t.Fatal(err)
				}
				got, err := validate.ReadInitTimescale(path)
				if err != nil {
					t.Fatalf("ReadInitTimescale: %v", err)
				}
				want, _ := validate.TimescaleFromInitBytes(clear)
				if got != want {
					t.Errorf("timescale = %d, want %d", got, want)
				}

				types := boxTypes(t, out)
				for _, banned := range []string{"encv", "enca", "sinf", "frma", "schm", "tenc", "pssh"} {
					if slices.Contains(types, banned) {
						t.Errorf("cleared init still has %s", banned)
					}
				}
				if !slices.Contains(types, tr.format) {
					t.Errorf("cleared init has no %s entry: %v", tr.format, types)
				}

				// The clear and encrypted fixtures come from the same
				// file, so the cleared stsd must equal the clear one.
				path = "moov/trak/mdia/minf/stbl/stsd"
				gotStsd := findBox(t, out, strings.Split(path, "/")...)
				wantStsd := findBox(t, clear, strings.Split(path, "/")...)
				if !bytes.Equal(out[gotStsd.Start:gotStsd.End], clear[wantStsd.Start:wantStsd.End]) {
					t.Errorf("cleared stsd differs from the clear fixture's")
				}

				again, err := ClearInit(out)
				if err != nil || !bytes.Equal(again, out) {
					t.Errorf("ClearInit is not idempotent (err %v)", err)
				}
				if tps, err := ReadInitProtection(out); tps != nil || err != nil {
					t.Errorf("cleared init reads as protected: %v, %v", tps, err)
				}
			})
		}
	}

	t.Run("clear init unchanged", func(t *testing.T) {
		clear := readFixture(t, "clear", fixtureTracks[0].dir, "init.mp4")
		out, err := ClearInit(clear)
		if err != nil || !bytes.Equal(out, clear) {
			t.Errorf("ClearInit(clear) changed it (err %v)", err)
		}
	})
}

func TestReadInitProtectionKeepsOtherTracksSampleSizes(t *testing.T) {
	be32 := func(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }
	trex := cenctest.Box("trex", slices.Concat(be32(0), be32(9), be32(1), be32(0), be32(7), be32(0)))
	data, err := cenctest.Insert(readFixture(t, SchemeCENC, fixtureTracks[0].dir, "init.mp4"), []string{"moov", "mvex"}, trex)
	if err != nil {
		t.Fatal(err)
	}
	tps, err := ReadInitProtection(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(tps) != 1 || tps[0].OtherSampleSizes[9] != 7 {
		t.Fatalf("ReadInitProtection = %+v, want OtherSampleSizes[9] = 7", tps)
	}
}

func TestTrackProtectionTrexOfAnotherTrack(t *testing.T) {
	tp := TrackProtection{TrackID: 1, DefaultSampleDescriptionIndex: 2, DefaultSampleSize: 3, OtherSampleSizes: map[uint32]uint32{9: 7}}
	for _, tc := range []struct {
		id   uint32
		want mp4frag.Trex
	}{
		{1, mp4frag.Trex{SampleDescriptionIndex: 2, Size: 3}},
		{9, mp4frag.Trex{Size: 7}},
		{5, mp4frag.Trex{}},
	} {
		if got := tp.trex(tc.id); got != tc.want {
			t.Errorf("trex(%d) = %+v, want %+v", tc.id, got, tc.want)
		}
	}
}

// withSecondProtectedEntry returns init with a copy of its encrypted sample
// entry appended to the stsd; mutate edits the copy before it is added.
func withSecondProtectedEntry(t *testing.T, init []byte, mutate func(entry []byte)) []byte {
	t.Helper()
	encv := findBox(t, init, "moov", "trak", "mdia", "minf", "stbl", "stsd", "encv")
	entry := slices.Clone(init[encv.Start:encv.End])
	if mutate != nil {
		mutate(entry)
	}
	out, err := cenctest.Insert(init, []string{"moov", "trak", "mdia", "minf", "stbl", "stsd"}, entry)
	if err != nil {
		t.Fatal(err)
	}
	stsd := findBox(t, out, "moov", "trak", "mdia", "minf", "stbl", "stsd")
	putU32(out, stsd.Body+4, 2) // entry_count
	return out
}

// Sample entries of one track that carry the same protection are one
// protected track listing both entries.
func TestReadInitProtectionAgreeingEntries(t *testing.T) {
	for _, variant := range encryptedVariants {
		t.Run(variant, func(t *testing.T) {
			tr := fixtureTracks[0]
			init := readFixture(t, variant, tr.dir, "init.mp4")
			want := fixtureProtection(t, variant, tr)
			want.ProtectedEntries = []uint32{1, 2}

			tps, err := ReadInitProtection(withSecondProtectedEntry(t, init, nil))
			if err != nil {
				t.Fatalf("ReadInitProtection: %v", err)
			}
			if len(tps) != 1 || !reflect.DeepEqual(tps[0], want) {
				t.Errorf("ReadInitProtection = %+v, want one track %+v", tps, want)
			}
		})
	}
}

// Sample entries of one track that differ in any protection field cannot be
// described by one TrackProtection, so the init is rejected.
func TestReadInitProtectionDifferingEntries(t *testing.T) {
	tencPath := []string{"encv", "sinf", "schi", "tenc"}
	tests := []struct {
		name    string
		variant string
		mutate  func(t *testing.T, entry []byte)
	}{
		{"scheme", SchemeCENC, func(t *testing.T, entry []byte) {
			schm := findBox(t, entry, "encv", "sinf", "schm")
			copy(entry[schm.Body+4:schm.Body+8], SchemeCBCS)
		}},
		{"kid", SchemeCENC, func(t *testing.T, entry []byte) {
			tenc := findBox(t, entry, tencPath...)
			entry[tenc.Body+8] ^= 0xFF
		}},
		{"is protected", SchemeCENC, func(t *testing.T, entry []byte) {
			tenc := findBox(t, entry, tencPath...)
			entry[tenc.Body+6] = 0
		}},
		{"per sample IV size", SchemeCENC, func(t *testing.T, entry []byte) {
			tenc := findBox(t, entry, tencPath...)
			entry[tenc.Body+7] = 8
		}},
		{"original format", SchemeCENC, func(t *testing.T, entry []byte) {
			frma := findBox(t, entry, "encv", "sinf", "frma")
			copy(entry[frma.Body:frma.End], "hvc1")
		}},
		{"constant IV", SchemeCBCS, func(t *testing.T, entry []byte) {
			tenc := findBox(t, entry, tencPath...)
			entry[tenc.End-1] ^= 0xFF
		}},
		{"crypt blocks", SchemeCBCS, func(t *testing.T, entry []byte) {
			tenc := findBox(t, entry, tencPath...)
			entry[tenc.Body+5] = 2<<4 | 9
		}},
		{"skip blocks", SchemeCBCS, func(t *testing.T, entry []byte) {
			tenc := findBox(t, entry, tencPath...)
			entry[tenc.Body+5] = 1<<4 | 8
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			init := readFixture(t, tt.variant, fixtureTracks[0].dir, "init.mp4")
			data := withSecondProtectedEntry(t, init, func(entry []byte) { tt.mutate(t, entry) })
			tps, err := ReadInitProtection(data)
			if !errors.Is(err, ErrUnsupportedScheme) || tps != nil {
				t.Fatalf("ReadInitProtection = %v, %v; want nil, ErrUnsupportedScheme", tps, err)
			}
			want := "track 1 has sample entries with different protection"
			if !strings.Contains(err.Error(), want) {
				t.Errorf("err = %q, want it to contain %q", err, want)
			}
		})
	}
}
