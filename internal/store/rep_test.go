package store

import (
	"maps"
	"os"
	"path/filepath"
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

// Repair keeps one record per segment file on disk: a record the caller knows
// beats the sidecar's, the sidecar fills in the rest, and one for a segment
// that left the disk is dropped. It reports the MPEG-TS and WebVTT segments
// that still have none, but not an fMP4 one, which a rebuild times itself.
func TestRepairRecordsPrefersKnownAndReportsUnplaced(t *testing.T) {
	l := RepLocation{DataDir: t.TempDir(), ChannelID: "ch", PeriodID: "0", MediaType: "video", ASID: "0", RepID: "r0"}
	for n, ext := range map[uint64]string{1: ExtTS, 2: ExtTS, 3: ExtTS, 4: ExtFMP4, 5: ExtVTT, 6: ExtFMP4} {
		if _, err := l.WriteSegment(n, ext, []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range []SegmentMeta{
		{SegNo: 1, StartPTS: 10}, {SegNo: 2, StartPTS: 20}, {SegNo: 9, StartPTS: 90},
	} {
		if err := l.AppendRecord(m); err != nil {
			t.Fatal(err)
		}
	}

	unplaced, err := l.RepairRecords([]SegmentMeta{{SegNo: 2, StartPTS: 200}, {SegNo: 4, StartPTS: 400}})
	if err != nil {
		t.Fatalf("RepairRecords: %v", err)
	}
	if !slices.Equal(unplaced, []uint64{3, 5}) {
		t.Errorf("unplaced = %v, want [3 5]", unplaced)
	}
	records, err := l.Records()
	if err != nil {
		t.Fatal(err)
	}
	want := map[uint64]int64{1: 10, 2: 200, 4: 400}
	if len(records) != len(want) {
		t.Errorf("records = %v, want segments 1, 2 and 4 only", records)
	}
	for n, start := range want {
		if got, ok := records[n]; !ok || got.StartPTS != start {
			t.Errorf("record %d = %+v (present %v), want StartPTS %d", n, got, ok, start)
		}
	}
}

// A representation with no segment files keeps its sidecar as it is.
func TestRepairRecordsLeavesARepWithoutSegmentsAlone(t *testing.T) {
	l := RepLocation{DataDir: t.TempDir(), ChannelID: "ch", PeriodID: "0", MediaType: "video", ASID: "0", RepID: "r0"}
	if err := l.AppendRecord(SegmentMeta{SegNo: 1}); err != nil {
		t.Fatal(err)
	}
	unplaced, err := l.RepairRecords(nil)
	if err != nil || len(unplaced) != 0 {
		t.Fatalf("RepairRecords = %v, %v; want nothing", unplaced, err)
	}
	if records, _ := l.Records(); len(records) != 1 {
		t.Errorf("records = %v, want the sidecar's record kept", records)
	}
}

// RepFiles lists the segment files only: not init.mp4, the sidecar, a
// directory named like a segment, or a stray file.
func TestRepFilesListsSegmentsOnly(t *testing.T) {
	l := RepLocation{DataDir: t.TempDir(), ChannelID: "ch", PeriodID: "0", MediaType: "video", ASID: "0", RepID: "r0"}
	for n, ext := range map[uint64]string{1: ExtTS, 2: ExtVTT, 3: ExtFMP4} {
		if _, err := l.WriteSegment(n, ext, make([]byte, n)); err != nil {
			t.Fatal(err)
		}
	}
	// Segment 3 also exists as TS; the fMP4 one wins.
	if _, err := l.WriteSegment(3, ExtTS, []byte("ts")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.InitPath(), []byte("init"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := l.AppendRecord(SegmentMeta{SegNo: 1}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(l.Dir(), "notes.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(l.Dir(), "7.m4s"), 0o755); err != nil {
		t.Fatal(err)
	}

	got, err := RepFiles(l.Dir())
	if err != nil {
		t.Fatal(err)
	}
	want := map[uint64]StoredFile{
		1: {SegNo: 1, Path: l.SegmentPath(1, ExtTS), Format: FormatTS, Size: 1},
		2: {SegNo: 2, Path: l.SegmentPath(2, ExtVTT), Format: FormatWebVTT, Size: 2},
		3: {SegNo: 3, Path: l.SegmentPath(3, ExtFMP4), Format: FormatFMP4, Size: 3},
	}
	if !maps.Equal(got, want) {
		t.Errorf("RepFiles = %+v, want %+v", got, want)
	}
	if none, err := RepFiles(filepath.Join(l.DataDir, "absent")); err != nil || len(none) != 0 {
		t.Errorf("RepFiles on a missing directory = %v, %v; want nothing", none, err)
	}
}
