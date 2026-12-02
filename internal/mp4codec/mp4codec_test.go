package mp4codec

import (
	"errors"
	"os"
	"slices"
	"testing"
)

// The expected strings are what Bento4's mp4info reports for each file
// ("Codec String"), an implementation independent of this one.
func TestFromInit(t *testing.T) {
	for _, tc := range []struct {
		file string
		want []string
	}{
		{"../../testdata/cenc/clear/video/avc1/init.mp4", []string{"avc1.42D00B"}},
		{"../../testdata/cenc/clear/audio/und/mp4a.40.2/init.mp4", []string{"mp4a.40.2"}},
		// Protected entries are named by their original format.
		{"../../testdata/cenc/cenc/video/avc1/init.mp4", []string{"avc1.42D00B"}},
		{"../../testdata/cenc/cbcs/audio/und/mp4a.40.2/init.mp4", []string{"mp4a.40.2"}},
		// Regular MP4s with two tracks, muxed audio and video.
		{"../../testdata/ts/h264_aac/ref.mp4", []string{"avc1.4D500B", "mp4a.40.2"}},
		{"../../testdata/ts/hevc_aac/ref.mp4", []string{"hev1.1.6.L30.90", "mp4a.40.2"}},
		{"../../testdata/ts/h264_mp3/ref.mp4", []string{"avc1.4D500B", "mp4a.6B"}},
		{"../../testdata/ts/h264_ac3/ref.mp4", []string{"avc1.4D500B", "ac-3"}},
		{"../../testdata/ts/h264_eac3/ref.mp4", []string{"avc1.4D500B", "ec-3"}},
	} {
		t.Run(tc.file, func(t *testing.T) {
			data, err := os.ReadFile(tc.file)
			if err != nil {
				t.Fatal(err)
			}
			got, err := FromInit(data)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("FromInit = %q, want %q", got, tc.want)
			}
		})
	}
}

// The example strings of ISO/IEC 14496-15 Annex E, built from the hvcC fields
// they describe.
func TestHEVCCodecString(t *testing.T) {
	hvcC := func(spaceTierProfile byte, compat uint32, constraints [6]byte, level byte) []byte {
		b := []byte{1, spaceTierProfile, byte(compat >> 24), byte(compat >> 16), byte(compat >> 8), byte(compat)}
		b = append(b, constraints[:]...)
		return append(b, level)
	}
	for _, tc := range []struct {
		name string
		hvcC []byte
		want string
	}{
		{"Main", hvcC(0x01, 0x60000000, [6]byte{0xB0}, 93), "hvc1.1.6.L93.B0"},
		{"Main 10 high tier", hvcC(0x22, 0x20000000, [6]byte{0xB0}, 120), "hvc1.2.4.H120.B0"},
		{"profile space 1, two constraint bytes", hvcC(0x41, 0x60000000, [6]byte{0x90, 0x02}, 93), "hvc1.A1.6.L93.90.2"},
		{"no constraint bytes", hvcC(0x01, 0x60000000, [6]byte{}, 30), "hvc1.1.6.L30"},
	} {
		if got := hevcCodec("hvc1", tc.hvcC); got != tc.want {
			t.Errorf("%s: hevcCodec = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestMP4ACodecString(t *testing.T) {
	// esds: version/flags, ES_Descriptor (ES_ID, flags) holding a
	// DecoderConfigDescriptor (object type, 12 bytes) holding the
	// AudioSpecificConfig.
	esds := func(esFlags byte, extra []byte, oti byte, asc []byte) []byte {
		dsi := append([]byte{0x05, byte(len(asc))}, asc...)
		dc := append([]byte{oti, 0x15, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, dsi...)
		dcd := append([]byte{0x04, 0x80, 0x80, 0x80, byte(len(dc))}, dc...)
		es := append(append([]byte{0, 1, esFlags}, extra...), dcd...)
		return append([]byte{0, 0, 0, 0, 0x03, byte(len(es))}, es...)
	}
	for _, tc := range []struct {
		name string
		esds []byte
		want string
	}{
		{"AAC LC", esds(0, nil, 0x40, []byte{0x11, 0x90}), "mp4a.40.2"},
		{"HE-AAC", esds(0, nil, 0x40, []byte{0x2B, 0x92, 0x08, 0x00}), "mp4a.40.5"},
		{"escaped object type 42 (USAC)", esds(0, nil, 0x40, []byte{0xF9, 0x40}), "mp4a.40.42"},
		{"stream dependence and URL fields", esds(0xC0, []byte{0, 2, 3, 'a', 'b', 'c'}, 0x40, []byte{0x11, 0x90}), "mp4a.40.2"},
		{"MP3", esds(0, nil, 0x6B, []byte{0}), "mp4a.6B"},
		{"no decoder config", []byte{0, 0, 0, 0, 0x03, 3, 0, 1, 0}, ""},
		{"truncated", []byte{0, 0, 0, 0, 0x03, 40, 0, 1}, ""},
	} {
		if got := mp4aCodec(tc.esds); got != tc.want {
			t.Errorf("%s: mp4aCodec = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestFromInitRefusesWhatIsNotAnInit(t *testing.T) {
	seg, err := os.ReadFile("../../testdata/cenc/clear/video/avc1/seg-1.m4s")
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"a media segment": seg,
		"truncated":       {0, 0, 0, 40, 'm', 'o', 'o', 'v'},
	} {
		if _, err := FromInit(data); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: err = %v, want ErrMalformed", name, err)
		}
	}
}
