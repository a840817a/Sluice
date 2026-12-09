package channel

import (
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/index/indextest"
)

// internal/channel has no tests of its own; everything it does is reached only
// through the httpapi end-to-end suite. buildStatus is one of the hand-rolled
// channel -> period -> AdaptationSet -> representation walks, so it is exactly
// the kind of code a refactor can quietly zero out — an admin status page that
// reports 0 segments everywhere looks plausible and breaks no other test.

// seg builds a one-second segment at the given segment number.
func seg(segNo uint64) index.SegmentState {
	return index.SegmentState{
		SegNo:     segNo,
		StartPTS:  int64(segNo) * 90000,
		EndPTS:    int64(segNo+1) * 90000,
		Timescale: 90000,
	}
}

// statusIndex builds an index with two periods, mixed statuses:
//
//	p0/AS 0/v0: 2 published, 1 committed
//	p0/AS 1/a0: 2 published, 1 expired
//	p1/AS 0/v0: 1 committed
func statusIndex(t *testing.T) *index.ChannelIndex {
	t.Helper()
	// A 1.5s window behind the period's live edge (3.0, where segment 2
	// ends) expires what ends before 1.5: segment 0, which ends at 1.0, but
	// not segment 1, which ends at 2.0.
	ci := index.NewChannelIndex(index.PublishAVBarrier, index.Retention{
		Bounded: true,
		Window:  index.Window{Depth: 1500 * time.Millisecond},
	})

	video := index.RepRef{PeriodID: "p0", ASID: "0", RepID: "v0", MediaType: index.MediaVideo}
	audio := index.RepRef{PeriodID: "p0", ASID: "1", RepID: "a0", MediaType: index.MediaAudio}
	indextest.Publish(t, ci, append(indextest.Segs(video, seg(1), seg(2)), indextest.Segs(audio, seg(1), seg(2))...)...)
	// Audio segment 0 arrives behind the window and expires as it commits.
	ci.Commit(audio, seg(0))
	// An audio AdaptationSet that has not received a segment yet holds the A/V
	// barrier, so a commit stays committed and unpublished. It is declared
	// after the publications above, which it would otherwise hold back.
	ci.Period("p0").AS("2").SetMediaType("audio")
	ci.Commit(index.RepRef{PeriodID: "p0", ASID: "0", RepID: "v0"}, seg(3))

	ci.Period("p1").AS("0").SetMediaType("video")
	ci.Period("p1").AS("1").SetMediaType("audio")
	ci.Commit(index.RepRef{PeriodID: "p1", ASID: "0", RepID: "v0"}, seg(1))

	return ci
}

// byPeriod indexes the result by period ID. buildStatus appends periods in map
// iteration order, which Go randomises, so any assertion keyed on slice
// position is flaky by construction.
func byPeriod(s ChannelStatus) map[string]PeriodStats {
	out := make(map[string]PeriodStats, len(s.Periods))
	for _, p := range s.Periods {
		out[p.PeriodID] = p
	}
	return out
}

func TestBuildStatusCountsEveryPeriodAndRepresentation(t *testing.T) {
	rt := completeRuntime(t, "ch1", Config{SourceURL: "http://example.com/live.mpd"}, withIndex(statusIndex(t)))

	s := buildStatus(rt)

	if s.ID != "ch1" {
		t.Errorf("ID = %q, want ch1", s.ID)
	}
	if s.SourceURL != "http://example.com/live.mpd" {
		t.Errorf("SourceURL = %q", s.SourceURL)
	}
	if !s.Running {
		t.Error("Running = false, want true")
	}
	if len(s.Periods) != 2 {
		t.Fatalf("got %d periods, want 2: %+v", len(s.Periods), s.Periods)
	}

	got := byPeriod(s)

	// p0 aggregates both AdaptationSets: video 2 published + 1 committed,
	// audio 2 published + 1 expired.
	if p := got["p0"]; p.Published != 4 || p.Committed != 1 || p.Expired != 1 {
		t.Errorf("p0 = %+v, want published=4 committed=1 expired=1", p)
	}
	if p := got["p1"]; p.Published != 0 || p.Committed != 1 || p.Expired != 0 {
		t.Errorf("p1 = %+v, want published=0 committed=1 expired=0", p)
	}
}

func TestBuildStatusModeStrings(t *testing.T) {
	for _, tc := range []struct {
		mode ChannelMode
		want string
	}{
		{ModeLive, "live"},
		{ModeTransitioning, "transitioning"},
		{ModeVOD, "vod"},
		{ModeStaticIngesting, "static_ingesting"},
	} {
		rt := completeRuntime(t, "ch1", Config{})
		driveMode(t, rt, tc.mode)
		if got := buildStatus(rt).Mode; got != tc.want {
			t.Errorf("mode %d: got %q, want %q", tc.mode, got, tc.want)
		}
	}
}

// A channel that completed a VOD transition must report counts from the
// full-history VOD index, not from the live index it was built alongside.
func TestBuildStatusUsesVODIndexOnlyInVODMode(t *testing.T) {
	live := index.NewChannelIndex(index.PublishAVBarrier, index.Retention{})
	vodRef := index.RepRef{PeriodID: "p0", ASID: "0", RepID: "v0", MediaType: index.MediaVideo}
	indextest.Publish(t, live, indextest.Segs(vodRef, seg(1))...)

	vod := index.NewChannelIndex(index.PublishAVBarrier, index.Retention{})
	for i := uint64(1); i <= 5; i++ {
		indextest.Publish(t, vod, indextest.Segs(vodRef, seg(i))...)
	}

	rt := completeRuntime(t, "ch1", Config{}, withIndex(live))
	rt.vod.setIndex(vod)

	// Still live: the VOD index exists but must be ignored.
	if p := byPeriod(buildStatus(rt))["p0"]; p.Published != 1 {
		t.Errorf("live mode published = %d, want 1 (from the live index)", p.Published)
	}

	// ModeStaticIngesting also reads the live index while segments download.
	driveMode(t, rt, ModeStaticIngesting)
	if p := byPeriod(buildStatus(rt))["p0"]; p.Published != 1 {
		t.Errorf("static_ingesting published = %d, want 1 (from the live index)", p.Published)
	}

	driveMode(t, rt, ModeVOD)
	if p := byPeriod(buildStatus(rt))["p0"]; p.Published != 5 {
		t.Errorf("vod mode published = %d, want 5 (from the VOD index)", p.Published)
	}
}

// VOD mode with no completed transition must fall back to the live index
// rather than panicking on a nil index.
func TestBuildStatusVODModeWithoutVODIndex(t *testing.T) {
	live := index.NewChannelIndex(index.PublishAVBarrier, index.Retention{})
	indextest.Publish(t, live, indextest.Segs(index.RepRef{PeriodID: "p0", ASID: "0", RepID: "v0", MediaType: index.MediaVideo}, seg(1))...)

	rt := completeRuntime(t, "ch1", Config{}, withIndex(live))
	driveMode(t, rt, ModeVOD)

	if p := byPeriod(buildStatus(rt))["p0"]; p.Published != 1 {
		t.Errorf("published = %d, want 1 (fallback to the live index)", p.Published)
	}
}

// Serving a manifest creates period state before any segment commits, so a
// period with no AdaptationSets is reachable and must still be reported — with
// zero counts rather than being dropped from the response.
func TestBuildStatusIncludesPeriodsWithNoAdaptationSets(t *testing.T) {
	ci := index.NewChannelIndex(index.PublishAVBarrier, index.Retention{})
	indextest.Publish(t, ci, indextest.Segs(index.RepRef{PeriodID: "p0", ASID: "0", RepID: "v0", MediaType: index.MediaVideo}, seg(1))...)
	ci.Period("p-empty") // created, never populated

	got := byPeriod(buildStatus(completeRuntime(t, "ch1", Config{}, withIndex(ci))))
	if len(got) != 2 {
		t.Fatalf("got %d periods, want 2: %v", len(got), got)
	}
	if p, ok := got["p-empty"]; !ok {
		t.Error("period with no AdaptationSets was dropped from the status")
	} else if p.Published != 0 || p.Committed != 0 || p.Expired != 0 {
		t.Errorf("p-empty = %+v, want all zeroes", p)
	}
}

func TestBuildStatusEmptyIndex(t *testing.T) {
	s := buildStatus(completeRuntime(t, "ch1", Config{}))
	if len(s.Periods) != 0 {
		t.Errorf("got %d periods for an empty index, want 0", len(s.Periods))
	}
	if !s.Running || s.Mode != "live" {
		t.Errorf("unexpected status for an empty index: %+v", s)
	}
}

// Manager.Channels reports every configured channel: a running one with its
// live status, a stopped one as not running.
func TestManagerChannelsListsEveryConfiguredChannel(t *testing.T) {
	m := newTestManager(t, configForTest(t))

	if got := m.Channels(); len(got) != 0 {
		t.Fatalf("empty manager reported %d channels", len(got))
	}

	for id, url := range map[string]string{"ch1": "u1", "ch2": "u2", "ch3": "u3"} {
		if err := m.store.Put(id, Config{SourceURL: url}); err != nil {
			t.Fatal(err)
		}
	}
	rt1 := completeRuntime(t, "ch1", Config{}, withIndex(statusIndex(t)))
	rt1.setConfig(Config{SourceURL: "u1"})
	rt2 := completeRuntime(t, "ch2", Config{})
	rt2.setConfig(Config{SourceURL: "u2"})

	m.mu.Lock()
	m.runtimes["ch1"] = rt1
	m.runtimes["ch2"] = rt2
	m.mu.Unlock()

	got := m.Channels()
	if len(got) != 3 {
		t.Fatalf("got %d channels, want 3", len(got))
	}
	if c, ok := got["ch1"]; !ok || !c.Status.Running || c.Status.SourceURL != "u1" || len(c.Status.Periods) != 2 {
		t.Errorf("ch1 = %+v", c)
	}
	if c, ok := got["ch2"]; !ok || !c.Status.Running || c.Status.SourceURL != "u2" || len(c.Status.Periods) != 0 {
		t.Errorf("ch2 = %+v", c)
	}
	if c, ok := got["ch3"]; !ok || c.Status.Running || c.Status.ID != "ch3" || c.Status.SourceURL != "u3" || c.Config.SourceURL != "u3" {
		t.Errorf("ch3, configured but stopped = %+v", c)
	}
}

// A config stored before intake filled in its defaults is reported with them,
// so the admin UI reads what the channel does, while the store keeps what it
// was given.
func TestChannelInfoFillsInDefaults(t *testing.T) {
	m := newTestManager(t, configForTest(t))
	if err := m.store.Put("old", Config{SourceURL: "http://127.0.0.1:1/m.mpd"}); err != nil {
		t.Fatal(err)
	}
	one, ok := m.Channel("old")
	if !ok {
		t.Fatal("Channel: not found")
	}
	for name, got := range map[string]Config{"Channel": one.Config.Config, "Channels": m.Channels()["old"].Config.Config} {
		if got.SourceType != SourceDASH || got.KeyMode != KeyModePassthrough {
			t.Errorf("%s: source_type %q, key_mode %q; want dash, passthrough", name, got.SourceType, got.KeyMode)
		}
		// The store names the default, off, for a switch a write leaves out.
		for field, v := range map[string]*bool{"enable_playready": got.EnablePlayReady, "enable_widevine": got.EnableWidevine} {
			if v == nil || *v {
				t.Errorf("%s: %s = %v, want false", name, field, v)
			}
		}
	}
	stored, _ := m.store.Get("old")
	if stored.SourceType != "" || stored.KeyMode != "" || stored.History != "" {
		t.Errorf("store = %+v, want the defaults left out", stored)
	}
	// Except the DRM switches, which every write names: a missing one on disk
	// is read as a channel stored before they existed (Store.load).
	if stored.EnablePlayReady == nil || *stored.EnablePlayReady || stored.EnableWidevine == nil || *stored.EnableWidevine {
		t.Errorf("store = %+v, want both DRM switches named off", stored)
	}
}
