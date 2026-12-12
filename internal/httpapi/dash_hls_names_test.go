package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/config"
)

// audioMediaLines are the EXT-X-MEDIA lines of an HLS master, with the
// gateway's own URI cut off.
func audioMediaLines(master string) []string {
	var out []string
	for _, line := range strings.Split(master, "\n") {
		if strings.HasPrefix(line, "#EXT-X-MEDIA:") {
			out = append(out, line[:strings.Index(line, ",URI=")])
		}
	}
	return out
}

func (f *fixture) masterAudio(id string) []string {
	f.t.Helper()
	code, body := f.get("/v1/channels/" + id + "/master.m3u8")
	if code != http.StatusOK {
		f.t.Fatalf("master: %d %s", code, body)
	}
	return audioMediaLines(string(body))
}

// A DASH source's HLS master names each audio rendition by the origin's Label
// and states the channel count of its AudioChannelConfiguration, in the VOD and
// after a restart with the origin gone.
func TestDASHSourceHLSMasterNamesAudioFromLabels(t *testing.T) {
	src := tracksSource(t)
	const id = "tracks"
	f := newFixture(t, withDataDir(t.TempDir()),
		withConfig(func(c *config.Config) {
			c.Worker = config.WorkerConfig{FetchWorkers: 2, MaxRetriesStatic: 2}
		}),
		withStoredChannel(id, ch.Config{SourceURL: src.URL + "/manifest.mpd", Enabled: true}))
	f.waitVODReady(id)

	want := []string{
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="English",LANGUAGE="en",CHANNELS="1",DEFAULT=YES,AUTOSELECT=YES`,
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="Japanese",LANGUAGE="ja",CHANNELS="1"`,
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="English commentary",LANGUAGE="en",CHANNELS="1"`,
	}
	equal := func(got []string) bool { return strings.Join(got, "\n") == strings.Join(want, "\n") }
	if got := f.masterAudio(id); !equal(got) {
		t.Errorf("audio renditions =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	src.Close()
	f = f.reboot()
	if got := f.masterAudio(id); !equal(got) {
		t.Errorf("after a restart, audio renditions =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// liveAudioVideoOrigin is a live origin with one video and one audio
// AdaptationSet, the audio one carrying what extra returns.
func liveAudioVideoOrigin(t *testing.T, extra func() string) *httptest.Server {
	t.Helper()
	ast := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	mux := http.NewServeMux()
	mux.HandleFunc("/manifest.mpd", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic" availabilityStartTime="%s" minimumUpdatePeriod="PT1S" timeShiftBufferDepth="PT60S" minBufferTime="PT2S">
  <Period id="p0" start="PT0S">
    <AdaptationSet mimeType="video/mp4">
      <SegmentTemplate timescale="90000" startNumber="1" initialization="$RepresentationID$-init.mp4" media="$RepresentationID$-$Number$.m4s">
        <SegmentTimeline><S t="0" d="180000" r="9"/></SegmentTimeline>
      </SegmentTemplate>
      <Representation id="v0" width="160" height="90" bandwidth="100000" codecs="avc1.42d00b"/>
    </AdaptationSet>
    <AdaptationSet mimeType="audio/mp4" lang="en">
      %s
      <SegmentTemplate timescale="90000" startNumber="1" initialization="$RepresentationID$-init.mp4" media="$RepresentationID$-$Number$.m4s">
        <SegmentTimeline><S t="0" d="180000" r="9"/></SegmentTimeline>
      </SegmentTemplate>
      <Representation id="a0" bandwidth="128000" codecs="mp4a.40.2"/>
    </AdaptationSet>
  </Period>
</MPD>`, ast, extra())
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "-init.mp4") {
			w.Write(fmp4Init(90000))
			return
		}
		var rep string
		var n int
		if _, err := fmt.Sscanf(r.URL.Path, "/%2s-%d.m4s", &rep, &n); err != nil || n < 1 || n > 10 {
			http.NotFound(w, r)
			return
		}
		w.Write(restartSegment(uint64(n-1)*180000, 'S'))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// The master follows the origin's newest MPD: a Label or channel
// configuration the origin changes or drops between refreshes changes or goes
// from the next master, and the VOD says what the last MPD said.
func TestDASHSourceHLSMasterFollowsTheOriginsNewestMPD(t *testing.T) {
	var phase atomic.Int32
	const cfg = `<AudioChannelConfiguration schemeIdUri="urn:mpeg:dash:23003:3:audio_channel_configuration:2011" value="%s"/>`
	phases := []string{
		`<Label>Main</Label>` + fmt.Sprintf(cfg, "2"),
		`<Label>Commentary</Label>` + fmt.Sprintf(cfg, "6"),
		``,
		`<Label>Final</Label>` + fmt.Sprintf(cfg, "1"),
	}
	origin := liveAudioVideoOrigin(t, func() string { return phases[phase.Load()] })
	const id = "live"
	f := newFixture(t, withDataDir(t.TempDir()),
		withConfig(func(c *config.Config) {
			c.Worker = config.WorkerConfig{FetchWorkers: 2, MaxRetriesStatic: 2}
		}),
		withStoredChannel(id, ch.Config{SourceURL: origin.URL + "/manifest.mpd", Enabled: true}))
	f.waitPlaylist("/v1/channels/"+id+"/media/a0.m3u8", 3)

	nameChannels := regexp.MustCompile(`NAME="([^"]*)",LANGUAGE="en"(,CHANNELS="(\d+)")?`)
	reads := func() string {
		code, body := f.get("/v1/channels/" + id + "/master.m3u8")
		if code != http.StatusOK {
			return ""
		}
		m := nameChannels.FindStringSubmatch(string(body))
		if m == nil {
			return ""
		}
		return m[1] + "/" + m[3]
	}
	for i, want := range []string{"Main/2", "Commentary/6", "en/", "Final/1"} {
		phase.Store(int32(i))
		waitFor(t, fmt.Sprintf("the master to follow origin MPD %d", i), func() bool { return reads() == want })
	}

	if w := f.admin(http.MethodPost, "/admin/api/channels/"+id+"/transition-to-vod", nil); w.Code != http.StatusAccepted {
		t.Fatalf("transition: %d %s", w.Code, w.Body.String())
	}
	f.waitVODReady(id)
	if got := reads(); got != "Final/1" {
		t.Errorf("the VOD's master names %q, want Final/1", got)
	}
	origin.Close()
	f = f.reboot()
	if got := reads(); got != "Final/1" {
		t.Errorf("the restored VOD's master names %q, want Final/1", got)
	}
}

// The master's NAME has no white space around the Label's text, and the DASH
// manifest still carries the Label as the origin wrote it.
func TestDASHSourceLabelWhiteSpaceIsTrimmedOnlyInTheMaster(t *testing.T) {
	const raw = "\n      Main　track  \n    "
	origin := liveAudioVideoOrigin(t, func() string { return "<Label>" + raw + "</Label>" })
	const id = "pretty"
	f := newFixture(t, withDataDir(t.TempDir()),
		withConfig(func(c *config.Config) {
			c.Worker = config.WorkerConfig{FetchWorkers: 2, MaxRetriesStatic: 2}
		}),
		withStoredChannel(id, ch.Config{SourceURL: origin.URL + "/manifest.mpd", Enabled: true}))
	f.waitPlaylist("/v1/channels/"+id+"/media/a0.m3u8", 1)

	waitFor(t, "the master to name the track", func() bool {
		lines := f.masterAudio(id)
		return len(lines) == 1 && strings.Contains(lines[0], "NAME=\"Main　track\",")
	})
	if got := f.servedTracks(id)["p0"][1].Labels; len(got) != 1 || got[0] != "|"+raw {
		t.Errorf("served Labels = %q, want the origin's text %q", got, "|"+raw)
	}
}

// outsideQuotes is line with the text of its quoted strings (and the escapes
// in them) left out, so what is left is the attribute list itself.
func outsideQuotes(line string) string {
	var b strings.Builder
	in := false
	for i := 0; i < len(line); i++ {
		switch c := line[i]; {
		case in && c == '\\':
			i++
		case c == '"':
			in = !in
			b.WriteByte(c)
		case !in:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// A lang the origin writes with a line break or a quote, and no Label, is a
// NAME that must not break the master: every line stays a tag or a URI.
func TestDASHSourceHostileLangKeepsTheMasterIntact(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/tracks/dash/manifest.mpd")
	if err != nil {
		t.Fatal(err)
	}
	for name, lang := range map[string]string{
		"line break": `lang="ja&#10;#EXT-X-ENDLIST"`,
		"quote":      `lang='ja",URI="x'`,
	} {
		t.Run(name, func(t *testing.T) {
			mpd := strings.Replace(string(raw), `lang="ja"`, lang, 1)
			mpd = strings.Replace(mpd, "<Label>Japanese</Label>\n\t\t\t<Representation id=\"3\"", "<Representation id=\"3\"", 1)
			files := http.FileServer(http.Dir("../../testdata/tracks/dash"))
			mux := http.NewServeMux()
			mux.HandleFunc("/manifest.mpd", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, mpd) })
			mux.Handle("/", files)
			origin := httptest.NewServer(mux)
			t.Cleanup(origin.Close)

			f := newFixture(t, withDataDir(t.TempDir()),
				withConfig(func(c *config.Config) {
					c.Worker = config.WorkerConfig{FetchWorkers: 2, MaxRetriesStatic: 2}
				}),
				withStoredChannel("hostile", ch.Config{SourceURL: origin.URL + "/manifest.mpd", Enabled: true}))
			f.waitVODReady("hostile")
			code, body := f.get("/v1/channels/hostile/master.m3u8")
			if code != http.StatusOK {
				t.Fatalf("master: %d %s", code, body)
			}
			media := 0
			for _, line := range strings.Split(strings.TrimSuffix(string(body), "\n"), "\n") {
				switch {
				case strings.HasPrefix(line, "#EXT-X-MEDIA:"):
					media++
					if strings.Count(outsideQuotes(line), ",URI=") != 1 {
						t.Errorf("the line has more than one URI: %q", line)
					}
				case strings.HasPrefix(line, "#EXT"), strings.HasPrefix(line, "http://"):
				default:
					t.Errorf("stray line %q in\n%s", line, body)
				}
			}
			if media != 3 {
				t.Errorf("%d EXT-X-MEDIA lines, want 3:\n%s", media, body)
			}
		})
	}
}
