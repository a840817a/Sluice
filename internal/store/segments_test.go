package store

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const tsTimescale = 90000

// minimalFMP4 returns the smallest file ReadStartPTS can read: a moof holding a
// traf holding a version-1 tfdt with the given BaseMediaDecodeTime.
func minimalFMP4(baseMediaDecodeTime uint64) []byte {
	tfdt := make([]byte, 0, 20)
	tfdt = binary.BigEndian.AppendUint32(tfdt, 20)
	tfdt = append(tfdt, 't', 'f', 'd', 't')
	tfdt = append(tfdt, 1, 0, 0, 0) // version 1, no flags
	tfdt = binary.BigEndian.AppendUint64(tfdt, baseMediaDecodeTime)

	traf := make([]byte, 0, 8+len(tfdt))
	traf = binary.BigEndian.AppendUint32(traf, uint32(8+len(tfdt)))
	traf = append(traf, 't', 'r', 'a', 'f')
	traf = append(traf, tfdt...)

	moof := make([]byte, 0, 8+len(traf))
	moof = binary.BigEndian.AppendUint32(moof, uint32(8+len(traf)))
	moof = append(moof, 'm', 'o', 'o', 'f')
	moof = append(moof, traf...)
	return moof
}

// minimalInit returns the smallest init ReadInitTimescale can read: a moov
// down to an mdhd with the given timescale.
func minimalInit(timescale uint32) []byte {
	box := func(name string, body []byte) []byte {
		b := binary.BigEndian.AppendUint32(nil, uint32(8+len(body)))
		b = append(b, name...)
		return append(b, body...)
	}
	mdhd := make([]byte, 24)
	binary.BigEndian.PutUint32(mdhd[12:16], timescale)
	return box("moov", box("trak", box("mdia", box("mdhd", mdhd))))
}

// tsRep is the representation writeTSRep fills.
func tsRep(dataDir string) RepLocation {
	return RepLocation{DataDir: dataDir, ChannelID: "ch1", PeriodID: "0", MediaType: "video", ASID: "0", RepID: "v0"}
}

// writeTSRep lays out n MPEG-TS segments plus their sidecar for one
// representation, as the processor would have on disk.
func writeTSRep(t *testing.T, dataDir string, n int, withKey bool) {
	t.Helper()
	l := tsRep(dataDir)
	for i := 0; i < n; i++ {
		segNo := uint64(i)
		if _, err := l.WriteSegment(segNo, ExtTS, []byte{0x47, byte(i)}); err != nil {
			t.Fatalf("write segment: %v", err)
		}
		m := SegmentMeta{
			SegNo:         segNo,
			StartPTS:      int64(i) * 4 * tsTimescale,
			EndPTS:        int64(i+1) * 4 * tsTimescale,
			Timescale:     tsTimescale,
			Discontinuity: i == 2,
		}
		if withKey {
			m.KeyURI = "https://drm.example.com/k1.bin"
			m.IV = []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, byte(i)}
		}
		if err := l.AppendRecord(m); err != nil {
			t.Fatalf("append meta: %v", err)
		}
	}
}

// segments reads l's segments back, failing the test on an error.
func segments(t *testing.T, l RepLocation) []StoredSegment {
	t.Helper()
	segs, err := l.Segments()
	if err != nil {
		t.Fatalf("Segments: %v", err)
	}
	return segs
}

// A representation whose segment numbers have a hole — a live channel that shed
// segments, or a static ingest that fetched stragglers far past its contiguous
// run — must not have the segment before the hole stretched across it. EndPTS
// comes from the next segment's StartPTS, which is only that segment's end when
// the two are actually adjacent.
//
// Before the fix the last contiguous segment absorbed the whole gap, which is
// how one audio segment came out claiming a 1423-second duration and dragged
// the VOD's mediaPresentationDuration with it.
func TestSegmentsDoNotStretchAcrossSegmentGap(t *testing.T) {
	const (
		segDur    = 96256
		straggler = 1535
	)
	l := RepLocation{DataDir: t.TempDir(), ChannelID: "ch", PeriodID: "1", MediaType: "audio", ASID: "1", RepID: "5"}
	if err := Write(l.InitPath(), minimalInit(48000)); err != nil {
		t.Fatal(err)
	}

	write := func(segNo uint64, pts uint64) {
		t.Helper()
		if _, err := l.WriteSegment(segNo, ExtFMP4, minimalFMP4(pts)); err != nil {
			t.Fatal(err)
		}
	}
	// A contiguous run of three, then a straggler far ahead — the shape the
	// broker's eviction left on disk.
	write(1, 0)
	write(2, segDur)
	write(3, 2*segDur)
	write(straggler, (straggler-1)*segDur)

	var seg3 *StoredSegment
	for _, s := range segments(t, l) {
		if s.SegNo == 3 {
			c := s
			seg3 = &c
		}
	}
	if seg3 == nil {
		t.Fatal("segment 3 not read back")
	}

	got := seg3.EndPTS - seg3.StartPTS
	t.Logf("segment 3: StartPTS=%d EndPTS=%d duration=%d", seg3.StartPTS, seg3.EndPTS, got)
	if got != segDur {
		t.Errorf("segment 3 duration = %d, want %d — it absorbed the gap up to segment %d",
			got, segDur, straggler)
	}
}

func TestSegmentsRestoreTSSegmentsFromSidecar(t *testing.T) {
	dir := t.TempDir()
	writeTSRep(t, dir, 5, false)

	segs := segments(t, tsRep(dir))
	if len(segs) != 5 {
		t.Fatalf("restored %d segments, want 5", len(segs))
	}
	byNo := make(map[uint64]StoredSegment, len(segs))
	for _, s := range segs {
		byNo[s.SegNo] = s
	}
	for i := uint64(0); i < 5; i++ {
		s, ok := byNo[i]
		if !ok {
			t.Fatalf("segment %d not restored", i)
		}
		if s.Timescale != tsTimescale {
			t.Errorf("segment %d Timescale = %d, want %d", i, s.Timescale, tsTimescale)
		}
		if want := int64(i) * 4 * tsTimescale; s.StartPTS != want {
			t.Errorf("segment %d StartPTS = %d, want %d", i, s.StartPTS, want)
		}
		if got := float64(s.EndPTS-s.StartPTS) / float64(s.Timescale); got < 3.99 || got > 4.01 {
			t.Errorf("segment %d duration = %v, want 4", i, got)
		}
		// TS segments are self-contained; an init path would be a lie.
		if s.InitPath != "" {
			t.Errorf("segment %d has InitPath %q, want empty", i, s.InitPath)
		}
	}
	// Discontinuity must survive the round trip.
	if !byNo[2].Discontinuity {
		t.Error("discontinuity flag lost across rebuild")
	}
	if byNo[1].Discontinuity {
		t.Error("discontinuity flag leaked onto a neighbouring segment")
	}
}

func TestSegmentsRestoreKeyMaterial(t *testing.T) {
	// Passthrough channels must be able to re-advertise EXT-X-KEY after a
	// restart, which needs both the key URI and the per-segment IV.
	dir := t.TempDir()
	writeTSRep(t, dir, 3, true)

	for _, s := range segments(t, tsRep(dir)) {
		if s.KeyURI != "https://drm.example.com/k1.bin" {
			t.Errorf("segment %d KeyURI = %q", s.SegNo, s.KeyURI)
		}
		if len(s.IV) != 16 {
			t.Errorf("segment %d IV is %d bytes, want 16", s.SegNo, len(s.IV))
		}
		if s.IV[15] != byte(s.SegNo) {
			t.Errorf("segment %d IV = %x, want the per-segment value", s.SegNo, s.IV)
		}
	}
}

func TestSegmentsSkipTSSegmentsWithNoMetadata(t *testing.T) {
	// A .ts file whose sidecar record is missing cannot be placed on the
	// timeline; serving it would put a wrong-duration entry in the playlist.
	dir := t.TempDir()
	writeTSRep(t, dir, 3, false)
	if _, err := tsRep(dir).WriteSegment(99, ExtTS, []byte{0x47}); err != nil {
		t.Fatal(err)
	}

	// A restored record-less segment would carry a zero SegmentMeta, so its
	// SegNo is 0, not 99: compare the whole set, not one number.
	segs := segments(t, tsRep(dir))
	if len(segs) != 3 {
		t.Fatalf("restored %d segments, want only the 3 with a sidecar record", len(segs))
	}
	for i, s := range segs {
		if s.SegNo != uint64(i) {
			t.Errorf("segment %d restored as SegNo %d", i, s.SegNo)
		}
		if strings.HasSuffix(s.Path, "99.ts") {
			t.Errorf("segment with no sidecar record was restored: %s", s.Path)
		}
	}
}

func TestSegmentsIgnoreSidecarFileAsSegment(t *testing.T) {
	dir := t.TempDir()
	writeTSRep(t, dir, 2, false)

	// The sidecar sits in the same directory as the segments; it must not be
	// mistaken for one.
	side := tsRep(dir).SidecarPath()
	if _, err := os.Stat(side); err != nil {
		t.Fatalf("sidecar missing: %v", err)
	}
	if filepath.Dir(side) != filepath.Dir(tsRep(dir).SegmentPath(0, ExtTS)) {
		t.Fatal("test setup: sidecar is not beside the segments")
	}

	if n := len(segments(t, tsRep(dir))); n != 2 {
		t.Errorf("restored %d segments, want exactly 2", n)
	}
}

// WebVTT, like MPEG-TS, carries no container timing: a subtitle segment's
// timing must come from the sidecar, not from a tfdt box.
func TestSegmentsRestoreWebVTTSegmentsFromSidecar(t *testing.T) {
	l := RepLocation{DataDir: t.TempDir(), ChannelID: "ch1", PeriodID: "0", MediaType: "text", ASID: "2", RepID: "s0"}
	for i := 0; i < 3; i++ {
		segNo := uint64(i)
		if _, err := l.WriteSegment(segNo, ExtVTT, []byte("WEBVTT\n")); err != nil {
			t.Fatal(err)
		}
		if err := l.AppendRecord(SegmentMeta{
			SegNo: segNo, StartPTS: int64(i) * 4 * tsTimescale, EndPTS: int64(i+1) * 4 * tsTimescale, Timescale: tsTimescale,
		}); err != nil {
			t.Fatal(err)
		}
	}
	segs := segments(t, l)
	if len(segs) != 3 {
		t.Fatalf("rebuilt %d subtitle segments, want 3", len(segs))
	}
	for _, s := range segs {
		start, end := float64(s.StartPTS)/float64(s.Timescale), float64(s.EndPTS)/float64(s.Timescale)
		if end-start != 4 || s.InitPath != "" {
			t.Errorf("segment %d: %.1fs..%.1fs init %q, want 4s long with no init", s.SegNo, start, end, s.InitPath)
		}
	}
}
