package index

import (
	"reflect"
	"testing"

	"github.com/a840817a/sluice/internal/store"
)

// A segment's sidecar record and what the disk reads back give a rebuild the
// state the segment was committed with: its timing, its discontinuity flag
// and the key it is still encrypted with.
func TestStoredRecordRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name, ext string
		timescale uint32
	}{
		{"ts", store.ExtTS, 90000},
		{"fmp4", store.ExtFMP4, 48000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := store.RepLocation{DataDir: t.TempDir(), ChannelID: "ch", PeriodID: "0", MediaType: MediaVideo, ASID: "0", RepID: "v0"}
			initPath := ""
			if tc.ext == store.ExtFMP4 {
				initPath = l.InitPath()
				if err := store.Write(initPath, minimalInit(tc.timescale)); err != nil {
					t.Fatal(err)
				}
			}
			const dur = 4000
			var want []SegmentState
			for n := uint64(7); n <= 8; n++ {
				start := int64(n) * dur
				data := []byte{0x47}
				if tc.ext == store.ExtFMP4 {
					data = minimalFMP4(uint64(start))
				}
				path, err := l.WriteSegment(n, tc.ext, data)
				if err != nil {
					t.Fatal(err)
				}
				seg := SegmentState{
					SegNo: n, StartPTS: start, EndPTS: start + dur, Timescale: tc.timescale,
					Path: path, InitPath: initPath,
					Discontinuity: n == 8,
					KeyURI:        "https://keys/k" + tc.name,
					IV:            []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, byte(n)},
				}
				if err := l.AppendRecord(RecordOf(seg)); err != nil {
					t.Fatal(err)
				}
				want = append(want, seg)
			}

			stored, err := l.Segments()
			if err != nil {
				t.Fatal(err)
			}
			var got []SegmentState
			for _, s := range stored {
				got = append(got, stateOf(s))
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("read back\n%+v\nwant\n%+v", got, want)
			}
		})
	}
}
