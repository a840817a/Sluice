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
