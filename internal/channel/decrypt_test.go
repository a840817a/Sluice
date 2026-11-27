package channel

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	gocfg "github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/dashdecrypt"
)

// A channel whose interrupted conversion cannot be recovered without losing
// a copy of an AdaptationSet does not start: ingest would write into the
// live directory and the copy moved aside would then be at risk.
func TestStartFailsWhenStagingUnrecoverable(t *testing.T) {
	dataDir := t.TempDir()
	channelDir := filepath.Join(dataDir, "c")
	for _, dir := range []string{
		filepath.Join(channelDir, "periods", "p0", "audio_1", "a0"),
		filepath.Join(channelDir, dashdecrypt.StagingDirName, "p0", "audio_1.old", "a0"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	m := newTestManager(t, gocfg.Config{Store: gocfg.StoreConfig{DataDir: dataDir}})
	rt, err := m.startForTest(context.Background(), "c", Config{
		SourceURL: "http://127.0.0.1:1/manifest.mpd", KeyMode: KeyModeDecrypt,
		ContentKeys: []string{"10101010101010101010101010101010:00112233445566778899aabbccddeeff"}, Enabled: true,
	})
	if err == nil || rt != nil || m.running("c") != nil {
		m.StopAll()
		t.Fatalf("start = %v, %v; want an error and no running channel", rt, err)
	}
	if _, err := os.Stat(filepath.Join(channelDir, dashdecrypt.StagingDirName, "p0", "audio_1.old")); err != nil {
		t.Errorf("the copy moved aside is gone: %v", err)
	}
}
