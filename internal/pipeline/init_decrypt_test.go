package pipeline

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/a840817a/sluice/internal/cenc"
	"github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/dashdecrypt"
	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/queue"
	"github.com/a840817a/sluice/internal/store"
)

const cencAudioDir = "../../testdata/cenc/cenc/audio/und/mp4a.40.2"

const cencAudioKey = "20202020202020202020202020202020:ffeeddccbbaa99887766554433221100"

// finishInit stores what the decrypt registry decided: the clear init when
// it decrypts the AdaptationSet, the init as the origin served it when it
// keeps it as ciphertext.
func TestFinishInitStoresTheRegistrysDecision(t *testing.T) {
	orig, err := os.ReadFile(filepath.Join(cencAudioDir, "init.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	clear, err := cenc.ClearInit(orig)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(clear, orig) {
		t.Fatal("fixture init is not encrypted")
	}

	for _, tc := range []struct {
		name string
		keys []string
		want []byte
	}{
		{"key held: the clear init", []string{cencAudioKey}, clear},
		{"no key: the init as served", nil, orig},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			ks := cenc.KeySet{}
			for _, s := range tc.keys {
				k, err := cenc.ParseKey(s)
				if err != nil {
					t.Fatal(err)
				}
				ks[k.KID] = k.Value
			}
			reg, err := dashdecrypt.Open(dir, "ch", ks, 0)
			if err != nil {
				t.Fatal(err)
			}
			pr := newInitPreparer(config.Config{}, index.NewChannelIndex(index.PublishImmediately, index.Retention{}))
			pr.protection = DASHDecrypt(reg)

			task := &queue.SegmentTask{ChannelID: "ch", PeriodID: "p0", ASID: "1", RepID: "a0", MediaType: "audio"}
			path := store.RepLocation{DataDir: dir, ChannelID: "ch", PeriodID: "p0", MediaType: "audio", ASID: "1", RepID: "a0"}.InitPath()
			ts, err := pr.finishInit(t.Context(), task, path, orig)
			if err != nil {
				t.Fatal(err)
			}
			if ts == 0 {
				t.Error("finishInit returned no timescale")
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, tc.want) {
				t.Errorf("stored init is not the registry's decision (%d bytes, want %d)", len(got), len(tc.want))
			}
		})
	}
}
