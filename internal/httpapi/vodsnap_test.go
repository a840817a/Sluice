package httpapi

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/config"
)

// A VOD transition synchronously snapshots its required manifest state before
// it publishes VOD, so a restarted gateway can serve without reaching the origin.
func TestVODTransitionSnapshotsManifestToDisk(t *testing.T) {
	origin := startClearDASHOrigin(t)

	dataDir := t.TempDir()
	f := newFixture(t, withDataDir(dataDir), withConfig(func(c *config.Config) {
		c.Worker = config.WorkerConfig{FetchWorkers: 2, MaxRetriesStatic: 2}
	}))
	f.createChannel("vodsnap", ch.Config{
		SourceURL: origin.URL + "/manifest.mpd",
		Enabled:   true,
	})

	// The origin's MPD is static, so the channel ingests everything and
	// transitions to VOD on its own once the broker drains.
	manifestPath := filepath.Join(dataDir, "vodsnap", "manifest.mpd")
	originSnapshotPath := filepath.Join(dataDir, "vodsnap", "origin.mpd")

	// VOD publication guarantees both required files are ready. Observing
	// just the first rename would race the second required write.
	f.waitMode("vodsnap", ch.ModeVOD.String())

	data, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read saved manifest: %v", err)
	}
	// A static manifest is what a restart needs; a dynamic one would send the
	// restored channel looking for a live edge that no longer exists.
	if got := string(data); !strings.Contains(got, `type="static"`) {
		t.Errorf("saved manifest is not static:\n%s", truncate(got, 400))
	}
	if !strings.Contains(string(data), "v1/channels/vodsnap/segments/") {
		t.Errorf("saved manifest does not point at this gateway:\n%s", truncate(string(data), 400))
	}

	// The raw origin MPD is saved beside it so the channel can be restored
	// without re-fetching.
	if _, err := os.Stat(originSnapshotPath); err != nil {
		t.Errorf("origin.mpd not saved alongside manifest.mpd: %v", err)
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
