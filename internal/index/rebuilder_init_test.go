package index

import (
	"encoding/binary"
	"os"
	"testing"

	"github.com/a840817a/sluice/internal/store"
)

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

// timedFMP4 is minimalFMP4 with a tfhd and a trun of one sample lasting dur, so
// the segment states its own length, as every real segment does.
func timedFMP4(baseMediaDecodeTime uint64, dur uint32) []byte {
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
	tfhd := box("tfhd", []byte{0, 0, 0, 0, 0, 0, 0, 1})
	tfdt := box("tfdt", []byte{1, 0, 0, 0}, binary.BigEndian.AppendUint64(nil, baseMediaDecodeTime))
	trun := box("trun", []byte{0, 0, 0x01, 0x00, 0, 0, 0, 1}, binary.BigEndian.AppendUint32(nil, dur))
	return box("moof", box("traf", tfhd, tfdt, trun))
}

// Invalid init must not become playable merely because the gateway restarted
// or entered VOD. An excluded audio track must not block usable video either.
func TestRebuildExcludesUnreadyInit(t *testing.T) {
	for _, mode := range []string{"live", "vod"} {
		for _, bad := range []string{"missing", "corrupt", "no mdhd", "zero timescale"} {
			t.Run(mode+"/"+bad, func(t *testing.T) {
				dir := t.TempDir()
				good := store.RepLocation{DataDir: dir, ChannelID: "ch", PeriodID: "p", MediaType: MediaVideo, ASID: "0", RepID: "v"}
				invalid := store.RepLocation{DataDir: dir, ChannelID: "ch", PeriodID: "p", MediaType: MediaAudio, ASID: "1", RepID: "a"}
				for _, loc := range []store.RepLocation{good, invalid} {
					if err := store.Write(loc.SegmentPath(1, store.ExtFMP4), minimalFMP4(0)); err != nil {
						t.Fatal(err)
					}
				}
				if err := store.Write(good.InitPath(), minimalInit(90000)); err != nil {
					t.Fatal(err)
				}
				var data []byte
				switch bad {
				case "corrupt":
					data = []byte("broken")
				case "no mdhd":
					data = []byte{0, 0, 0, 8, 'm', 'o', 'o', 'v'}
				case "zero timescale":
					data = minimalInit(0)
				}
				if data != nil {
					if err := os.WriteFile(invalid.InitPath(), data, 0o644); err != nil {
						t.Fatal(err)
					}
				}
				retention := Retention{Bounded: true}
				if mode == "vod" {
					retention = Retention{}
				}
				ci := NewChannelIndex(PublishAVBarrier, retention)
				if err := RebuildFromDisk(ci, dir, "ch"); err != nil {
					t.Fatal(err)
				}
				if rep := ci.FindRep("p", "1", "a"); rep != nil && len(rep.Published())+len(rep.Committed()) != 0 {
					t.Fatal("unready audio was rebuilt")
				}
				rep := ci.FindRep("p", "0", "v")
				if rep == nil || len(rep.Published()) != 1 || rep.Published()[0].Timescale != 90000 {
					t.Fatal("usable video was not published")
				}
			})
		}
	}
}

// A rebuild under the A/V barrier, as for a DASH channel entering VOD,
// publishes every stored text segment, including those past the end of the
// video and audio, just as live ingest published them.
func TestRebuildPublishesTextUnderTheAVBarrier(t *testing.T) {
	for _, mode := range []string{"live", "vod"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			tracks := []struct {
				loc  store.RepLocation
				segs int
			}{
				{store.RepLocation{DataDir: dir, ChannelID: "ch", PeriodID: "p", MediaType: MediaVideo, ASID: "0", RepID: "v"}, 2},
				{store.RepLocation{DataDir: dir, ChannelID: "ch", PeriodID: "p", MediaType: MediaAudio, ASID: "1", RepID: "a"}, 2},
				{store.RepLocation{DataDir: dir, ChannelID: "ch", PeriodID: "p", MediaType: MediaText, ASID: "2", RepID: "t"}, 3},
			}
			for _, tr := range tracks {
				if err := store.Write(tr.loc.InitPath(), minimalInit(1000)); err != nil {
					t.Fatal(err)
				}
				for no := 1; no <= tr.segs; no++ {
					if err := store.Write(tr.loc.SegmentPath(uint64(no), store.ExtFMP4), minimalFMP4(uint64(no-1)*2000)); err != nil {
						t.Fatal(err)
					}
				}
			}
			retention := Retention{Bounded: true}
			if mode == "vod" {
				retention = Retention{}
			}
			ci := NewChannelIndex(PublishAVBarrier, retention)
			if err := RebuildFromDisk(ci, dir, "ch"); err != nil {
				t.Fatal(err)
			}
			for _, tr := range tracks {
				rep := ci.FindRep("p", tr.loc.ASID, tr.loc.RepID)
				if rep == nil {
					t.Fatalf("%s representation not rebuilt", tr.loc.MediaType)
				}
				if got := len(rep.Published()); got != tr.segs {
					t.Errorf("%s: %d of %d segments published", tr.loc.MediaType, got, tr.segs)
				}
			}
		})
	}
}

// A text segment with no adjacent successor, as a lone one or the first before
// a gap, is rebuilt with a length, not zero. A zero-length segment is published
// by text (the A/V barrier does not hold it back) and then fails the whole
// local manifest.
func TestRebuildGivesIsolatedTextSegmentsALength(t *testing.T) {
	for _, segNos := range [][]uint64{{1}, {1, 3, 4}} {
		dir := t.TempDir()
		loc := store.RepLocation{DataDir: dir, ChannelID: "ch", PeriodID: "p", MediaType: MediaText, ASID: "2", RepID: "t"}
		if err := store.Write(loc.InitPath(), minimalInit(1000)); err != nil {
			t.Fatal(err)
		}
		for _, no := range segNos {
			if err := store.Write(loc.SegmentPath(no, store.ExtFMP4), timedFMP4(no*2000, 2000)); err != nil {
				t.Fatal(err)
			}
		}
		ci := NewChannelIndex(PublishAVBarrier, Retention{})
		if err := RebuildFromDisk(ci, dir, "ch"); err != nil {
			t.Fatal(err)
		}
		rep := ci.FindRep("p", "2", "t")
		if rep == nil || len(rep.Published()) != len(segNos) {
			t.Fatalf("segments %v: not all published", segNos)
		}
		for _, s := range rep.Published() {
			if s.EndPTS <= s.StartPTS {
				t.Errorf("segments %v: segment %d published with StartPTS=%d EndPTS=%d", segNos, s.SegNo, s.StartPTS, s.EndPTS)
			}
		}
	}
}
