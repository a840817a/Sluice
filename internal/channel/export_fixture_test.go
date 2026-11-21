package channel

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gocfg "github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/store"
)

// The clear fixture of testdata/cenc: one video and one audio Representation,
// each an init and numbered segments (the audio's fifth never passes the A/V
// barrier, so it is stored but unpublished).
const clearFixtures = "../../testdata/cenc/clear"

type fixtureRep struct {
	repID, mediaType, asID, dir string
	segments                    int
}

var clearReps = []fixtureRep{
	{repID: "v", mediaType: "video", asID: "0", dir: "video/avc1", segments: 4},
	{repID: "a", mediaType: "audio", asID: "1", dir: "audio/und/mp4a.40.2", segments: 5},
}

func exportLoc(dataDir, channel, period string, r fixtureRep) store.RepLocation {
	return store.RepLocation{DataDir: dataDir, ChannelID: channel, PeriodID: period,
		MediaType: r.mediaType, ASID: r.asID, RepID: r.repID}
}

// seedClearPeriod stores the clear fixture as one Period of channel, with
// the origin MPDs a VOD transition leaves behind: the Period's own copy, and
// the channel's last origin MPD, which lists this Period. A restart in VOD
// cannot describe the media without them (ADR-0012).
func seedClearPeriod(t *testing.T, dataDir, channel, period string) {
	t.Helper()
	mpd := clearOriginMPD(t, period)
	if err := store.Write(store.PeriodOriginMPDPath(dataDir, channel, period), mpd); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(filepath.Join(store.ChannelDir(dataDir, channel), vodUpstreamFile), mpd); err != nil {
		t.Fatal(err)
	}
	for _, r := range clearReps {
		loc := exportLoc(dataDir, channel, period, r)
		if err := os.MkdirAll(loc.Dir(), 0o755); err != nil {
			t.Fatal(err)
		}
		copyFile(t, filepath.Join(clearFixtures, r.dir, "init.mp4"), loc.InitPath())
		for n := 1; n <= r.segments; n++ {
			copyFile(t, filepath.Join(clearFixtures, r.dir, fmt.Sprintf("seg-%d.m4s", n)), loc.SegmentPath(uint64(n), store.ExtFMP4))
		}
	}
}

// clearOriginMPD is the clear fixture's MPD as an origin would serve it for
// Period period, with the Representation IDs clearReps stores it under.
func clearOriginMPD(t *testing.T, period string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(clearFixtures, "manifest.mpd"))
	if err != nil {
		t.Fatal(err)
	}
	mpd := strings.Replace(string(b), "<Period>", fmt.Sprintf("<Period id=%q>", period), 1)
	for _, r := range clearReps {
		mpd = strings.Replace(mpd, fmt.Sprintf("id=%q", r.dir), fmt.Sprintf("id=%q", r.repID), 1)
	}
	return []byte(mpd)
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	b, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// vodChannel starts channel id as a VOD restored from the media seeded in
// dataDir and returns its manager and runtime.
func vodChannel(t *testing.T, id string, seed func(dataDir string)) (*Manager, *Runtime, string) {
	t.Helper()
	dataDir := t.TempDir()
	if seed != nil {
		seed(dataDir)
	}
	m := newTestManager(t, gocfg.Config{
		Store:  gocfg.StoreConfig{DataDir: dataDir},
		Worker: gocfg.WorkerConfig{FetchWorkers: 1},
	})
	t.Cleanup(m.StopAll)
	rt, err := m.startForTest(context.Background(), id, Config{
		SourceURL: "http://127.0.0.1:1/manifest.mpd", Enabled: true, IsVOD: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return m, rt, dataDir
}

func gocfgFor(dataDir string) gocfg.Config {
	return gocfg.Config{
		Store:  gocfg.StoreConfig{DataDir: dataDir},
		Worker: gocfg.WorkerConfig{FetchWorkers: 1},
	}
}
