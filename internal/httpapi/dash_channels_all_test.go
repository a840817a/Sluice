package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/config"
)

// twoAudioStream is a live origin of two audio AdaptationSets, the main
// track a0 and the commentary a1, each with a Label. config says which of
// them state an AudioChannelConfiguration on their Representation.
func twoAudioStream(t *testing.T, config func() (main, commentary bool)) *httptest.Server {
	t.Helper()
	ast := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	mux := http.NewServeMux()
	mux.HandleFunc("/manifest.mpd", func(w http.ResponseWriter, r *http.Request) {
		main, commentary := config()
		set := func(rep, label string, configured bool, value string) string {
			cc := ""
			if configured {
				cc = `<AudioChannelConfiguration schemeIdUri="urn:mpeg:dash:23003:3:audio_channel_configuration:2011" value="` + value + `"/>`
			}
			return fmt.Sprintf(`<AdaptationSet mimeType="audio/mp4" lang="en"><Label>%s</Label>
      <SegmentTemplate timescale="90000" startNumber="1" initialization="%s/init.mp4" media="%s/$Number$.m4s">
        <SegmentTimeline><S t="0" d="180000" r="9"/></SegmentTimeline>
      </SegmentTemplate>
      <Representation id="%s" bandwidth="128000" codecs="mp4a.40.2">%s</Representation></AdaptationSet>`, label, rep, rep, rep, cc)
		}
		fmt.Fprintf(w, `<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic" availabilityStartTime="%s" minimumUpdatePeriod="PT1S" timeShiftBufferDepth="PT60S" minBufferTime="PT2S">
  <Period id="p0" start="PT0S">%s%s</Period>
</MPD>`, ast, set("a0", "Main", main, "2"), set("a1", "Commentary", commentary, "6"))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		var n int
		switch name := strings.TrimPrefix(r.URL.Path, "/"); {
		case strings.HasSuffix(name, "/init.mp4"):
			w.Write(fmp4Init(90000))
		default:
			_, file, _ := strings.Cut(name, "/")
			if _, err := fmt.Sscanf(file, "%d.m4s", &n); err != nil || n < 1 || n > 10 {
				http.NotFound(w, r)
				return
			}
			w.Write(restartSegment(uint64(n-1)*180000, 'S'))
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// A source where only the commentary states a channel configuration serves
// none, and every Label; the configurations all appear when the origin's next
// MPD gives the main track one too, and all go when it takes it away again.
// The VOD the channel becomes, and the one a restart restores, say what the
// last MPD said.
func TestDASHChannelConfigurationsNeedEveryAudioRepresentation(t *testing.T) {
	var phase atomic.Int32
	// phase -> which of the main track and the commentary state a configuration
	states := [][2]bool{{false, true}, {true, true}, {false, true}}
	origin := twoAudioStream(t, func() (bool, bool) {
		s := states[phase.Load()]
		return s[0], s[1]
	})
	dataDir := t.TempDir()
	const id = "two"
	f := newFixture(t, withDataDir(dataDir),
		withConfig(func(c *config.Config) {
			c.Worker = config.WorkerConfig{FetchWorkers: 2, MaxRetriesStatic: 2}
		}),
		withStoredChannel(id, ch.Config{SourceURL: origin.URL + "/manifest.mpd", Enabled: true}))
	f.waitSegments(id, 3)

	labels := []string{"|Main", "|Commentary"}
	none := []setTracks{{Labels: labels[:1], Reps: [][]string{nil}}, {Labels: labels[1:], Reps: [][]string{nil}}}
	all := []setTracks{{Labels: labels[:1], Reps: [][]string{{"2"}}}, {Labels: labels[1:], Reps: [][]string{{"6"}}}}
	servedIs := func(want []setTracks) func() bool {
		return func() bool { return reflect.DeepEqual(f.servedTracks(id)["p0"], want) }
	}
	for i, want := range [][]setTracks{none, all, none} {
		phase.Store(int32(i))
		waitFor(t, fmt.Sprintf("the manifest to follow origin MPD %d", i), servedIs(want))
	}

	if w := f.admin(http.MethodPost, "/admin/api/channels/"+id+"/transition-to-vod", nil); w.Code != http.StatusAccepted {
		t.Fatalf("transition: %d %s", w.Code, w.Body.String())
	}
	f.waitVODReady(id)
	if !servedIs(none)() {
		t.Errorf("the VOD names %+v, want %+v", f.servedTracks(id)["p0"], none)
	}
	origin.Close()
	f = f.reboot()
	if !servedIs(none)() {
		t.Errorf("the restored VOD names %+v, want %+v", f.servedTracks(id)["p0"], none)
	}
}
