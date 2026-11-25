package store

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestFormats(t *testing.T) {
	// fMP4: moof(traf(tfdt)) then mdat, the smallest segment ValidateSegment accepts.
	fmp4 := minimalFMP4(4200)
	fmp4 = binary.BigEndian.AppendUint32(fmp4, 12)
	fmp4 = append(fmp4, 'm', 'd', 'a', 't', 0, 0, 0, 0)

	ts := bytes.Repeat(append([]byte{0x47}, make([]byte, 187)...), 3)
	vtt := []byte("WEBVTT\n\n00:00.000 --> 00:01.000\nhi\n")
	junk := []byte("<html>origin error page</html>")

	tests := []struct {
		format           Format
		name, ext, ctype string
		needsInit        bool
		timed            bool
		good             []byte
		wantPTS          int64
	}{
		{FormatFMP4, "fmp4", ExtFMP4, "video/mp4", true, true, fmp4, 4200},
		{FormatTS, "ts", ExtTS, "video/mp2t", false, false, ts, 0},
		{FormatWebVTT, "webvtt", ExtVTT, "text/vtt", false, false, vtt, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.format
			if f.String() != tc.name || f.Ext() != tc.ext || f.ContentType() != tc.ctype {
				t.Errorf("String/Ext/ContentType = %q %q %q, want %q %q %q",
					f.String(), f.Ext(), f.ContentType(), tc.name, tc.ext, tc.ctype)
			}
			if f.NeedsInit() != tc.needsInit || f.TimedByContainer() != tc.timed {
				t.Errorf("NeedsInit/TimedByContainer = %v %v, want %v %v",
					f.NeedsInit(), f.TimedByContainer(), tc.needsInit, tc.timed)
			}

			loc := RepLocation{DataDir: "/data", ChannelID: "ch1", PeriodID: "p0", MediaType: "video", ASID: "0", RepID: "720p"}
			path := loc.SegmentPath(7, f.Ext())
			if got := FormatOfPath(path); got != f {
				t.Errorf("FormatOfPath(%q) = %v, want %v", path, got, f)
			}

			pts, err := f.Validate(tc.good, false)
			if err != nil || pts != tc.wantPTS {
				t.Errorf("Validate(good) = %d, %v; want %d, nil", pts, err, tc.wantPTS)
			}
			if _, err := f.Validate(junk, false); err == nil {
				t.Error("Validate(junk) accepted an error page")
			}
		})
	}

	// Ciphertext is checked by length only: a whole number of AES blocks
	// passes without a sync byte, and a clear-text check would reject it.
	cipher := bytes.Repeat([]byte{0xAB}, 64)
	if _, err := FormatTS.Validate(cipher, true); err != nil {
		t.Errorf("Validate(ciphertext, true) = %v, want nil", err)
	}
	if _, err := FormatTS.Validate(cipher, false); err == nil {
		t.Error("Validate(ciphertext, false) accepted bytes with no sync byte")
	}

	if got := FormatOfPath("/data/ch/12.unknown"); got != FormatFMP4 {
		t.Errorf("FormatOfPath(unknown extension) = %v, want FormatFMP4", got)
	}
}
