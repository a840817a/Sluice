package cenc

import (
	"errors"
	"slices"
	"testing"
)

func TestJudgeInit(t *testing.T) {
	all := fixtureKeys(t)
	video, audio := fixtureTracks[0], fixtureTracks[1]
	partial := KeySet{}
	for kid, k := range all {
		if kid.String() == audio.kid {
			partial[kid] = k
		}
	}

	for _, variant := range encryptedVariants {
		for _, tt := range []struct {
			name    string
			keys    KeyLookup
			missing bool
		}{
			{"all keys", all.Lookup, false},
			{"partial keys", partial.Lookup, true},
			{"nil keys", nil, true},
		} {
			t.Run(variant+"/video/"+tt.name, func(t *testing.T) {
				init := readFixture(t, variant, video.dir, "init.mp4")
				v := JudgeInit(init, tt.keys)
				if v.Err != nil {
					t.Fatalf("Err = %v", v.Err)
				}
				if v.Protection == nil || v.Protection.KID.String() != video.kid {
					t.Fatalf("Protection = %+v, want the track of KID %s", v.Protection, video.kid)
				}
				if len(v.KIDs) != 1 || v.KIDs[0].String() != video.kid {
					t.Errorf("KIDs = %v, want [%s]", v.KIDs, video.kid)
				}
				var want []string
				if tt.missing {
					want = []string{video.kid}
				}
				var got []string
				for _, k := range v.Missing {
					got = append(got, k.String())
				}
				if !slices.Equal(got, want) {
					t.Errorf("Missing = %v, want %v", got, want)
				}
				if v.Decryptable() == tt.missing {
					t.Errorf("Decryptable = %v with missing %v", v.Decryptable(), tt.missing)
				}
			})
		}
	}

	t.Run("clear", func(t *testing.T) {
		v := JudgeInit(readFixture(t, "clear", video.dir, "init.mp4"), nil)
		if v.Protection != nil || v.KIDs != nil || v.Missing != nil || v.Err != nil || !v.Decryptable() {
			t.Errorf("verdict = %+v, want the zero value", v)
		}
	})

	t.Run("unsupported scheme", func(t *testing.T) {
		init := readFixture(t, SchemeCENC, video.dir, "init.mp4")
		schm := findBox(t, init, "moov", "trak", "mdia", "minf", "stbl", "stsd", "encv", "sinf", "schm")
		copy(init[schm.Body+4:schm.Body+8], "cens")
		v := JudgeInit(init, all.Lookup)
		if !errors.Is(v.Err, ErrUnsupportedScheme) || v.Decryptable() || v.Protection != nil {
			t.Errorf("verdict = %+v, want Err wrapping ErrUnsupportedScheme", v)
		}
	})

	t.Run("malformed", func(t *testing.T) {
		v := JudgeInit([]byte("not an init"), all.Lookup)
		if v.Err == nil || v.Decryptable() {
			t.Errorf("verdict = %+v, want Err", v)
		}
	})
}
