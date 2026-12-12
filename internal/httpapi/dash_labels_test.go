package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/config"
	imdp "github.com/a840817a/sluice/internal/mpd"
	"github.com/a840817a/sluice/internal/store"
)

// setTracks is what a served manifest says about one AdaptationSet's Labels
// and AudioChannelConfiguration elements: the set's own, and each
// Representation's.
type setTracks struct {
	Labels []string
	Set    []string
	Reps   [][]string
}

// servedTracks reads the Labels and configurations of every AdaptationSet of
// every period of a served manifest, by period ID.
func servedTracks(t *testing.T, data []byte) map[string][]setTracks {
	t.Helper()
	p, err := imdp.Parse(data)
	if err != nil {
		t.Fatalf("parse served manifest: %v\n%s", err, data)
	}
	config := func(ccs []imdp.ChannelConfiguration) []string {
		var out []string
		for _, c := range ccs {
			out = append(out, c.Value)
		}
		return out
	}
	out := make(map[string][]setTracks)
	for _, period := range p.Periods {
		for _, as := range period.AdaptationSets {
			st := setTracks{Set: config(as.ChannelConfigurations)}
			for _, l := range as.Labels {
				st.Labels = append(st.Labels, l.Lang+"|"+l.Text)
			}
			for _, rep := range as.Representations {
				st.Reps = append(st.Reps, config(rep.ChannelConfigurations))
			}
			out[period.ID] = append(out[period.ID], st)
		}
	}
	return out
}

func (f *fixture) servedTracks(id string) map[string][]setTracks {
	f.t.Helper()
	code, body := f.get("/v1/channels/" + id + "/manifest.mpd")
	if code != http.StatusOK {
		f.t.Fatalf("manifest: %d %s", code, body)
	}
	return servedTracks(f.t, body)
}

// tracksSource serves testdata/tracks/dash, the static source with a Label on
// every AdaptationSet and an AudioChannelConfiguration on each audio
// Representation.
func tracksSource(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.FileServer(http.Dir("../../testdata/tracks/dash")))
	t.Cleanup(srv.Close)
	return srv
}

const monoConfig = "1"

var (
	timelineEntry  = regexp.MustCompile(`<S [^>]*>`)
	timelineRepeat = regexp.MustCompile(`\br="(\d+)"`)
)

// waitSegments waits until the served manifest lists at least want segments
// of the channel's current period. The origins here are audio only, which
// serve no HLS media playlist to count them in.
func (f *fixture) waitSegments(id string, want int) {
	f.t.Helper()
	waitFor(f.t, fmt.Sprintf("the manifest of %s to list %d segments", id, want), func() bool {
		code, body := f.get("/v1/channels/" + id + "/manifest.mpd")
		if code != http.StatusOK {
			return false
		}
		n := 0
		for _, s := range timelineEntry.FindAllString(string(body), -1) {
			n++
			if m := timelineRepeat.FindStringSubmatch(s); m != nil {
				r, _ := strconv.Atoi(m[1])
				n += r
			}
		}
		return n >= want
	})
}

// A DASH source's Labels and channel configurations reach the served
// manifest per AdaptationSet, in the live-to-VOD transition's manifest and in
// the one a restarted gateway serves from the origin MPD it saved, with the
// origin gone.
func TestDASHLabelsAndChannelConfigurationsAreServed(t *testing.T) {
	src := tracksSource(t)
	dataDir := t.TempDir()
	const id = "tracks"
	f := newFixture(t, withDataDir(dataDir),
		withConfig(func(c *config.Config) {
			c.Worker = config.WorkerConfig{FetchWorkers: 2, MaxRetriesStatic: 2}
		}),
		withStoredChannel(id, ch.Config{SourceURL: src.URL + "/manifest.mpd", Enabled: true}))
	f.waitVODReady(id)

	want := []setTracks{
		{Reps: [][]string{nil, nil}},
		{Labels: []string{"|English"}, Reps: [][]string{{monoConfig}}},
		{Labels: []string{"|Japanese"}, Reps: [][]string{{monoConfig}}},
		{Labels: []string{"|English commentary"}, Reps: [][]string{{monoConfig}}},
		{Labels: []string{"|English"}, Reps: [][]string{nil}},
		{Labels: []string{"|Japanese"}, Reps: [][]string{nil}},
	}
	if got := f.servedTracks(id)["0"]; !reflect.DeepEqual(got, want) {
		t.Errorf("served AdaptationSets = %+v\nwant %+v", got, want)
	}

	src.Close()
	f = f.reboot()
	if got := f.servedTracks(id)["0"]; !reflect.DeepEqual(got, want) {
		t.Errorf("after a restart, AdaptationSets = %+v\nwant %+v", got, want)
	}
}

// A channel stored before the gateway served these elements has nothing new
// on disk: its saved origin MPD is read as it always was, and a source that
// never stated them is served without them.
func TestStoredChannelWithoutLabelsLoadsAsBefore(t *testing.T) {
	origin := startClearDASHOrigin(t)
	dataDir := t.TempDir()
	const id = "old"
	f := newFixture(t, withDataDir(dataDir),
		withConfig(func(c *config.Config) {
			c.Worker = config.WorkerConfig{FetchWorkers: 2, MaxRetriesStatic: 2}
		}),
		withStoredChannel(id, ch.Config{SourceURL: origin.URL + "/manifest.mpd", Enabled: true}))
	f.waitVODReady(id)
	_, before := f.get("/v1/channels/" + id + "/manifest.mpd")
	origin.Close()

	f = f.reboot()
	if mode := f.status(id).Mode; mode != "vod" {
		t.Fatalf("mode after a restart = %q, want vod", mode)
	}
	_, after := f.get("/v1/channels/" + id + "/manifest.mpd")
	if string(after) != string(before) {
		t.Errorf("manifest after a restart differs:\n%s\nwant\n%s", after, before)
	}
	if strings.Contains(string(after), "<Label") || strings.Contains(string(after), "AudioChannelConfiguration") {
		t.Errorf("a source that states neither is served with one:\n%s", after)
	}
}

// labelStream is a live origin whose period is named by period and whose one
// audio AdaptationSet carries the elements extra returns. It is audio because
// a manifest serves a Period's configurations only for audio Representations.
func labelStream(t *testing.T, period func() string, extra func() string) *httptest.Server {
	t.Helper()
	ast := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	mux := http.NewServeMux()
	mux.HandleFunc("/manifest.mpd", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic" availabilityStartTime="%s" minimumUpdatePeriod="PT1S" timeShiftBufferDepth="PT60S" minBufferTime="PT2S">
  <Period id="%s" start="PT0S">
    <AdaptationSet mimeType="audio/mp4">
      %s
      <SegmentTemplate timescale="90000" startNumber="1" initialization="init.mp4" media="$Number$.m4s">
        <SegmentTimeline><S t="0" d="180000" r="9"/></SegmentTimeline>
      </SegmentTemplate>
      <Representation id="v0" bandwidth="128000" codecs="mp4a.40.2"/>
    </AdaptationSet>
  </Period>
</MPD>`, ast, period(), extra())
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/init.mp4" {
			w.Write(fmp4Init(90000))
			return
		}
		var n int
		if _, err := fmt.Sscanf(r.URL.Path, "/%d.m4s", &n); err != nil || n < 1 || n > 10 {
			http.NotFound(w, r)
			return
		}
		w.Write(restartSegment(uint64(n-1)*180000, 'S'))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// The served manifest of a live channel follows the origin's newest MPD, as
// it does for lang and Role: a Label or configuration the origin changes,
// removes or adds between refreshes changes, goes and comes in the next
// manifest. The VOD the channel becomes, and the one a restart restores,
// say what the last MPD said.
func TestDASHLabelFollowsTheOriginsNewestMPD(t *testing.T) {
	var phase atomic.Int32
	phases := []string{
		`<Label lang="en">Main</Label><AudioChannelConfiguration schemeIdUri="urn:x" value="2"/>`,
		`<Label lang="en">Fish &amp; "Chips"</Label><Label>second</Label><AudioChannelConfiguration schemeIdUri="urn:x" value="6"/>`,
		``,
		`<Label>Final</Label><AudioChannelConfiguration schemeIdUri="urn:x" value="1"/>`,
	}
	origin := labelStream(t, func() string { return "p0" }, func() string { return phases[phase.Load()] })
	dataDir := t.TempDir()
	const id = "live"
	f := newFixture(t, withDataDir(dataDir),
		withConfig(func(c *config.Config) {
			c.Worker = config.WorkerConfig{FetchWorkers: 2, MaxRetriesStatic: 2}
		}),
		withStoredChannel(id, ch.Config{SourceURL: origin.URL + "/manifest.mpd", Enabled: true}))
	f.waitSegments(id, 3)

	servedIs := func(want setTracks) func() bool {
		return func() bool {
			sets := f.servedTracks(id)["p0"]
			return len(sets) == 1 && sets[0].Reps != nil && reflect.DeepEqual(sets[0].Labels, want.Labels) && reflect.DeepEqual(sets[0].Set, want.Set)
		}
	}
	for i, want := range []setTracks{
		{Labels: []string{"en|Main"}, Set: []string{"2"}},
		{Labels: []string{`en|Fish & "Chips"`, "|second"}, Set: []string{"6"}},
		{},
		{Labels: []string{"|Final"}, Set: []string{"1"}},
	} {
		phase.Store(int32(i))
		waitFor(t, fmt.Sprintf("the manifest to follow origin MPD %d", i), servedIs(want))
	}

	if w := f.admin(http.MethodPost, "/admin/api/channels/"+id+"/transition-to-vod", nil); w.Code != http.StatusAccepted {
		t.Fatalf("transition: %d %s", w.Code, w.Body.String())
	}
	f.waitVODReady(id)
	final := setTracks{Labels: []string{"|Final"}, Set: []string{"1"}}
	if !servedIs(final)() {
		t.Errorf("the VOD names %+v, want %+v", f.servedTracks(id)["p0"], final)
	}
	origin.Close()
	f = f.reboot()
	if !servedIs(final)() {
		t.Errorf("the restored VOD names %+v, want %+v", f.servedTracks(id)["p0"], final)
	}
}

// A period the origin's last MPD no longer lists is described by the copy the
// gateway saved while the period was listed (ADR-0008), Labels and
// configurations with the rest: the old period keeps what its MPD said, the
// listed one what the last said, after the transition and after a restart.
func TestDASHVODKeepsLabelsOfPeriodsTheLastMPDDoesNotList(t *testing.T) {
	for _, tc := range []struct {
		name, second string
		wantIDs      [2]string
	}{
		{name: "origin_restart", second: "p0", wantIDs: [2]string{"p0", "p0.r1"}},
		{name: "period_left_the_mpd", second: "p1", wantIDs: [2]string{"p0", "p1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var switched atomic.Bool
			ast := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
			mux := http.NewServeMux()
			mux.HandleFunc("/manifest.mpd", func(w http.ResponseWriter, r *http.Request) {
				period, start, first, count, label, cc := "p0", "PT0S", 10, 5, "Old", "2"
				if switched.Load() {
					period, start, first, count, label, cc = tc.second, "PT0S", 1, 8, "New", "6"
					if tc.second == "p1" {
						start = "PT10S"
					}
				}
				fmt.Fprintf(w, `<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic" availabilityStartTime="%s" minimumUpdatePeriod="PT1S" timeShiftBufferDepth="PT60S" minBufferTime="PT2S">
  <Period id="%s" start="%s">
    <AdaptationSet mimeType="audio/mp4">
      <Label>%s</Label>
      <SegmentTemplate timescale="90000" startNumber="%d" initialization="init.mp4" media="$Number$.m4s">
        <SegmentTimeline><S t="0" d="180000" r="%d"/></SegmentTimeline>
      </SegmentTemplate>
      <Representation id="v0" bandwidth="128000" codecs="mp4a.40.2">
        <AudioChannelConfiguration schemeIdUri="urn:x" value="%s"/>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`, ast, period, start, label, first, count-1, cc)
			})
			mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/init.mp4" {
					w.Write(fmp4Init(90000))
					return
				}
				first, count := 10, 5
				if switched.Load() {
					first, count = 1, 8
				}
				var n int
				if _, err := fmt.Sscanf(r.URL.Path, "/%d.m4s", &n); err != nil || n < first || n >= first+count {
					http.NotFound(w, r)
					return
				}
				w.Write(restartSegment(uint64(n-first)*180000, 'S'))
			})
			origin := httptest.NewServer(mux)
			t.Cleanup(origin.Close)

			dataDir := t.TempDir()
			const id = "periods"
			f := newFixture(t, withDataDir(dataDir),
				withConfig(func(c *config.Config) {
					c.Worker = config.WorkerConfig{FetchWorkers: 2, MaxRetriesStatic: 2}
				}),
				withStoredChannel(id, ch.Config{SourceURL: origin.URL + "/manifest.mpd", Enabled: true}))
			f.waitSegments(id, 5)
			switched.Store(true)
			f.waitSegments(id, 8)
			if w := f.admin(http.MethodPost, "/admin/api/channels/"+id+"/transition-to-vod", nil); w.Code != http.StatusAccepted {
				t.Fatalf("transition: %d %s", w.Code, w.Body.String())
			}
			f.waitVODReady(id)

			want := map[string][]setTracks{
				tc.wantIDs[0]: {{Labels: []string{"|Old"}, Reps: [][]string{{"2"}}}},
				tc.wantIDs[1]: {{Labels: []string{"|New"}, Reps: [][]string{{"6"}}}},
			}
			if got := f.servedTracks(id); !reflect.DeepEqual(got, want) {
				t.Errorf("VOD manifest = %+v\nwant %+v", got, want)
			}
			// The origin's last MPD lists one period; the other is read back
			// from the copy saved in its directory.
			if _, err := os.Stat(store.PeriodOriginMPDPath(dataDir, id, tc.wantIDs[0])); err != nil {
				t.Fatalf("no saved copy of period %s: %v", tc.wantIDs[0], err)
			}
			origin.Close()
			f = f.reboot()
			if got := f.servedTracks(id); !reflect.DeepEqual(got, want) {
				t.Errorf("restored VOD manifest = %+v\nwant %+v", got, want)
			}
		})
	}
}
