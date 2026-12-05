package pipeline

import (
	"bytes"
	"encoding/binary"
	"os"
	"slices"
	"testing"

	"github.com/a840817a/sluice/internal/cenc"
	"github.com/a840817a/sluice/internal/cenc/cenctest"
	"github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/dashdecrypt"
	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/queue"
)

const (
	cencVideoKey = "10101010101010101010101010101010:00112233445566778899aabbccddeeff"
	// rotationKey's KID appears only in a fragment's own seig sample group.
	rotationKey = "50505050505050505050505050505050:505152535455565758595a5b5c5d5e5f"
)

func parseKey(t *testing.T, s string) cenc.Key {
	t.Helper()
	k, err := cenc.ParseKey(s)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// rotatedVideoSegment is the clear fixture's first video segment encrypted
// with every sample in the fragment's own seig group under rotation's KID,
// and the samples outside it under def's.
func rotatedVideoSegment(t *testing.T, def, rotation cenc.Key) []byte {
	t.Helper()
	clear, err := os.ReadFile("../../testdata/cenc/clear/video/avc1/seg-1.m4s")
	if err != nil {
		t.Fatal(err)
	}
	i := bytes.Index(clear, []byte("trun"))
	if i < 0 {
		t.Fatal("segment has no trun")
	}
	groups := make([]uint32, binary.BigEndian.Uint32(clear[i+8:]))
	for n := range groups {
		groups[n] = cenctest.LocalBase + 1
	}
	seg, err := cenctest.Rotate(clear, cenctest.Rotation{
		Default: cenctest.Group{Protected: true, IVSize: 16, KID: def.KID},
		Local:   []cenctest.Group{{Protected: true, IVSize: 8, KID: rotation.KID}},
		Index:   groups,
		Keys:    map[[16]byte][16]byte{def.KID: def.Value, rotation.KID: rotation.Value},
	})
	if err != nil {
		t.Fatal(err)
	}
	return seg
}

// A refetch into a VOD stores a withheld segment without ending its record,
// which the VOD ends once it has republished naming it; a live ingest that
// stores a withheld segment after all ends the record there and then.
func TestDASHDecryptRefetchLeavesTheRecord(t *testing.T) {
	video, rotation := parseKey(t, cencVideoKey), parseKey(t, rotationKey)
	init, err := os.ReadFile("../../testdata/cenc/cenc/video/avc1/init.mp4")
	if err != nil {
		t.Fatal(err)
	}
	seg := rotatedVideoSegment(t, video, rotation)

	for _, tc := range []struct {
		name       string
		protection func(*dashdecrypt.Registry) Protection
		recorded   bool
	}{
		{"DASHDecryptRefetch", DASHDecryptRefetch, true},
		{"DASHDecrypt", DASHDecrypt, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			reg, err := dashdecrypt.Open(dir, "ch", cenc.KeySet{video.KID: video.Value}, 0)
			if err != nil {
				t.Fatal(err)
			}
			in := intakeOf(config.Config{Store: config.StoreConfig{DataDir: dir}}, "ch",
				index.NewChannelIndex(index.PublishImmediately, index.Retention{}))
			in.inits.protection = tc.protection(reg)
			task := &queue.SegmentTask{ChannelID: "ch", PeriodID: "p0", ASID: "0", RepID: "v0",
				MediaType: index.MediaVideo, SegNo: 1, Format: queue.FormatFMP4}
			if _, err := in.inits.finishInit(t.Context(), task, location(dir, task).InitPath(), init); err != nil {
				t.Fatal(err)
			}

			// Withheld: its samples rotate to a KID with no key.
			if out := in.Store(t.Context(), task, slices.Clone(seg)); out.Stored || out.Stage != StageDecrypt {
				t.Fatalf("Outcome = %+v, want refused at decrypt", out)
			}
			reg.AddKeys([]cenc.Key{rotation}, nil)
			if got := reg.PlanRefetch(nil); len(got) != 1 || got[0].RepKey() != task.RepKey() || got[0].SegNo != task.SegNo {
				t.Fatalf("PlanRefetch = %+v, want the withheld segment", got)
			}

			if out := in.Store(t.Context(), task, slices.Clone(seg)); !out.Stored {
				t.Fatalf("Outcome = %+v with the key held, want stored", out)
			}
			if got := len(reg.PlanRefetch(nil)) == 1; got != tc.recorded {
				t.Errorf("segment still recorded after it was stored: %v, want %v", got, tc.recorded)
			}
		})
	}
}
