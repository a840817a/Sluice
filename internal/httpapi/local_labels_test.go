package httpapi

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/config"
)

var (
	localLabel  = regexp.MustCompile(`<Label[^>]*>([^<]*)</Label>`)
	localConfig = regexp.MustCompile(`<AudioChannelConfiguration [^>]*value="([^"]*)"`)
)

// readLocalMPD waits for the VOD transition to write local.mpd (a channel
// reports VOD before it does) and returns it.
func readLocalMPD(t *testing.T, dataDir, id string) (string, []byte) {
	t.Helper()
	path := filepath.Join(dataDir, id, "local.mpd")
	waitFor(t, "local.mpd at "+path, func() bool {
		_, err := os.Stat(path)
		return err == nil
	})
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, data
}

// local.mpd carries the origin's Labels and the AudioChannelConfiguration of
// each audio Representation, as the served manifest does.
func TestLocalMPDCarriesLabelsAndChannelConfigurations(t *testing.T) {
	src := tracksSource(t)
	dataDir := t.TempDir()
	const id = "tracks"
	f := newFixture(t, withDataDir(dataDir),
		withConfig(func(c *config.Config) {
			c.Worker = config.WorkerConfig{FetchWorkers: 2, MaxRetriesStatic: 2}
		}),
		withStoredChannel(id, ch.Config{SourceURL: src.URL + "/manifest.mpd", Enabled: true}))
	f.waitVODReady(id)

	_, data := readLocalMPD(t, dataDir, id)
	var labels, configs []string
	for _, m := range localLabel.FindAllStringSubmatch(string(data), -1) {
		labels = append(labels, m[1])
	}
	for _, m := range localConfig.FindAllStringSubmatch(string(data), -1) {
		configs = append(configs, m[1])
	}
	if got, want := strings.Join(labels, "|"), "English|Japanese|English commentary|English|Japanese"; got != want {
		t.Errorf("local.mpd Labels = %q, want %q\n%s", got, want, data)
	}
	if got, want := strings.Join(configs, "|"), "1|1|1"; got != want {
		t.Errorf("local.mpd configurations = %q, want %q", got, want)
	}
}

// A channel directory written before local.mpd carried these elements loads
// as it is: the restart serves the VOD from what was saved and does not write
// local.mpd again, so that file keeps what it had.
func TestLocalMPDWrittenBeforeLabelsIsLeftAlone(t *testing.T) {
	src := tracksSource(t)
	dataDir := t.TempDir()
	const id = "old"
	f := newFixture(t, withDataDir(dataDir),
		withConfig(func(c *config.Config) {
			c.Worker = config.WorkerConfig{FetchWorkers: 2, MaxRetriesStatic: 2}
		}),
		withStoredChannel(id, ch.Config{SourceURL: src.URL + "/manifest.mpd", Enabled: true}))
	f.waitVODReady(id)
	path, data := readLocalMPD(t, dataDir, id)

	old := regexp.MustCompile(`<Label[^>]*>[^<]*</Label>\n?|<AudioChannelConfiguration [^>]*/>\n?`).ReplaceAllString(string(data), "")
	if old == string(data) || strings.Contains(old, "<Label") || strings.Contains(old, "AudioChannelConfiguration") {
		t.Fatalf("the old local.mpd was not made:\n%s", old)
	}
	if err := os.WriteFile(path, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	src.Close()

	f = f.reboot()
	if mode := f.status(id).Mode; mode != "vod" {
		t.Fatalf("mode after a restart = %q, want vod", mode)
	}
	if got := f.servedTracks(id)["0"]; len(got) != 6 || len(got[1].Labels) != 1 {
		t.Errorf("the restarted channel serves %+v", got)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != old {
		t.Errorf("a restart rewrote local.mpd:\n%s", after)
	}
}
