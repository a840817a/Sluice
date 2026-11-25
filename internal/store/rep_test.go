package store

import (
	"slices"
	"testing"
)

// Compaction keeps the record of every segment whose file is still in the
// representation's directory, in each stored format, and drops the records
// of segments that left the disk.
func TestCompactRecordsKeepsSegmentsStillOnDisk(t *testing.T) {
	for _, ext := range []string{ExtFMP4, ExtTS, ExtVTT} {
		t.Run(ext, func(t *testing.T) {
			l := RepLocation{DataDir: t.TempDir(), ChannelID: "ch", PeriodID: "0", MediaType: "video", ASID: "0", RepID: "r0"}
			for n := uint64(1); n <= 3; n++ {
				if err := l.AppendRecord(SegmentMeta{SegNo: n, StartPTS: int64(n), EndPTS: int64(n + 1), Timescale: 1}); err != nil {
					t.Fatal(err)
				}
			}
			// Segment 2 has expired off disk.
			for _, n := range []uint64{1, 3} {
				if _, err := l.WriteSegment(n, ext, []byte("x")); err != nil {
					t.Fatal(err)
				}
			}

			if err := l.CompactRecords(); err != nil {
				t.Fatalf("CompactRecords: %v", err)
			}
			records, err := l.Records()
			if err != nil {
				t.Fatal(err)
			}
			var kept []uint64
			for n := range records {
				kept = append(kept, n)
			}
			slices.Sort(kept)
			if !slices.Equal(kept, []uint64{1, 3}) {
				t.Errorf("records after compaction = %v, want [1 3]", kept)
			}
		})
	}
}
