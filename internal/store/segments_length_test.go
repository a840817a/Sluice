package store

import (
	"encoding/binary"
	"testing"
)

// timedFMP4 is minimalFMP4 plus a tfhd and, when durs is given, a trun with
// one sample of each duration, so the segment states its own length.
func timedFMP4(baseMediaDecodeTime uint64, durs ...uint32) []byte {
	box := func(name string, body ...[]byte) []byte {
		var n int
		for _, b := range body {
			n += len(b)
		}
		out := binary.BigEndian.AppendUint32(nil, uint32(8+n))
		out = append(out, name...)
		for _, b := range body {
			out = append(out, b...)
		}
		return out
	}
	tfhd := box("tfhd", []byte{0, 0, 0, 0, 0, 0, 0, 1}) // version/flags 0, track 1
	tfdt := box("tfdt", []byte{1, 0, 0, 0}, binary.BigEndian.AppendUint64(nil, baseMediaDecodeTime))
	kids := [][]byte{tfhd, tfdt}
	if len(durs) > 0 {
		body := []byte{0, 0, 0x01, 0x00} // flags: sample-duration-present
		body = binary.BigEndian.AppendUint32(body, uint32(len(durs)))
		for _, d := range durs {
			body = binary.BigEndian.AppendUint32(body, d)
		}
		kids = append(kids, box("trun", body))
	}
	return box("moof", box("traf", kids...))
}

// No stored segment may come back with zero length. One with an adjacent
// successor ends at the successor's tfdt; one without states its own length
// (its trun), else borrows from the nearest adjacent pair, ahead or behind,
// and is never stretched across a gap.
func TestSegmentsNeverZeroLength(t *testing.T) {
	const dur = 90000
	cases := []struct {
		name     string
		segNos   []uint64
		withTrun bool             // segments carry their own sample durations
		wantDur  map[uint64]int64 // expected length; others only need to be > 0
	}{
		{"lone segment", []uint64{1}, true, map[uint64]int64{1: dur}},
		{"leading segment before a gap", []uint64{1, 3, 4}, true, map[uint64]int64{1: dur, 3: dur}},
		{"leading pair then straggler", []uint64{1, 2, 3, 9}, true, map[uint64]int64{1: dur, 2: dur, 3: dur, 9: dur}},
		{"leading segment without trun borrows the pair ahead", []uint64{1, 3, 4}, false, map[uint64]int64{1: dur, 3: dur}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := RepLocation{DataDir: t.TempDir(), ChannelID: "ch", PeriodID: "0", MediaType: "text", ASID: "0", RepID: "t0"}
			if err := Write(l.InitPath(), minimalInit(90000)); err != nil {
				t.Fatal(err)
			}
			for _, n := range tc.segNos {
				// Start times follow the segment number, so a delta taken
				// across a gap would be wrong, not merely different.
				pts := n * dur
				data := timedFMP4(pts)
				if tc.withTrun {
					data = timedFMP4(pts, dur)
				}
				if _, err := l.WriteSegment(n, ExtFMP4, data); err != nil {
					t.Fatal(err)
				}
			}
			got := segments(t, l)
			if len(got) != len(tc.segNos) {
				t.Fatalf("read back %d segments, want %d", len(got), len(tc.segNos))
			}
			for _, s := range got {
				d := s.EndPTS - s.StartPTS
				if d <= 0 {
					t.Errorf("segment %d: StartPTS=%d EndPTS=%d, zero or negative length", s.SegNo, s.StartPTS, s.EndPTS)
				}
				if want, ok := tc.wantDur[s.SegNo]; ok && d != want {
					t.Errorf("segment %d: length %d, want %d", s.SegNo, d, want)
				}
			}
		})
	}
}
