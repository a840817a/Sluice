package dashingest

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/queue"
)

// baseURLWatcher is a watcher whose manifest lives at mpdURL.
func baseURLWatcher(mpdURL string) *Watcher {
	return NewWatcher(config.Config{Origin: config.OriginConfig{SourceURL: mpdURL}},
		"ch", nil, index.NewChannelIndex(index.PublishAVBarrier, index.Retention{}), queue.NewBroker(0))
}

// tasksByRep groups tasks by representation ID, in discovery order.
func tasksByRep(tasks []*queue.SegmentTask) map[string][]*queue.SegmentTask {
	out := map[string][]*queue.SegmentTask{}
	for _, t := range tasks {
		out[t.RepID] = append(out[t.RepID], t)
	}
	return out
}

// An AdaptationSet's BaseURL is one step of the chain from the manifest to a
// segment. A SegmentList or SegmentBase representation with no BaseURL of its
// own must not take that step a second time.
func TestRelativeAdaptationSetBaseURLAppliesOnce(t *testing.T) {
	file, idxStart, idxEnd := segmentBaseFile(t, 1000, 2000, 1500)
	origin := startRangeOrigin(t, file, &rangeOrigin{})

	raw := fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static"
     mediaPresentationDuration="PT6S" minBufferTime="PT2S">
  <Period id="p0" duration="PT6S">
    <AdaptationSet mimeType="audio/mp4" contentType="audio">
      <BaseURL>audio/</BaseURL>
      <Representation id="a0" bandwidth="64000" codecs="mp4a.40.2">
        <SegmentList timescale="1000" duration="2000">
          <Initialization sourceURL="init.mp4"/>
          <SegmentURL media="1.m4s"/>
        </SegmentList>
      </Representation>
    </AdaptationSet>
    <AdaptationSet mimeType="video/mp4" contentType="video">
      <BaseURL>video.mp4</BaseURL>
      <Representation id="v0" bandwidth="800000" codecs="avc1.64001f" width="640" height="360">
        <SegmentBase timescale="90000" indexRange="%d-%d">
          <Initialization range="0-%d"/>
        </SegmentBase>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`, idxStart, idxEnd, sbInitSize-1)

	p := parseMPD(t, raw)
	w := baseURLWatcher(origin.URL + "/live/manifest.mpd")

	tasks, _ := w.discoverTasks(context.Background(), p, time.Now(), nil, nil, nil)
	byRep := tasksByRep(tasks)

	a0 := byRep["a0"]
	if len(a0) != 1 {
		t.Fatalf("a0 has %d tasks, want 1", len(a0))
	}
	if got, want := a0[0].URL, origin.URL+"/live/audio/1.m4s"; got != want {
		t.Errorf("a0 URL = %q, want %q", got, want)
	}
	if got, want := a0[0].InitURL, origin.URL+"/live/audio/init.mp4"; got != want {
		t.Errorf("a0 InitURL = %q, want %q", got, want)
	}

	v0 := byRep["v0"]
	if len(v0) != 3 {
		t.Fatalf("v0 has %d tasks, want 3", len(v0))
	}
	for i, task := range v0 {
		if got, want := task.URL, origin.URL+"/live/video.mp4"; got != want {
			t.Errorf("v0 task %d URL = %q, want %q", i, got, want)
		}
	}
}

// Every BaseURL a level lists is an alternative for every base above it, so
// each segment has one URL per distinct base. A base that two paths through
// the chain reach is one alternative, not two.
func TestAlternativeBaseURLsBecomeDistinctFallbacks(t *testing.T) {
	const raw = `<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static"
     mediaPresentationDuration="PT4S" minBufferTime="PT2S">
  <BaseURL>https://a.test/</BaseURL>
  <BaseURL>https://b.test/</BaseURL>
  <Period id="p0" duration="PT4S">
    <AdaptationSet mimeType="video/mp4" contentType="video">
      <Representation id="v0" bandwidth="800000" codecs="avc1.64001f" width="640" height="360">
        <BaseURL>https://a.test/v0/</BaseURL>
        <BaseURL>https://c.test/v0/</BaseURL>
        <SegmentTemplate timescale="1000" duration="2000" startNumber="1"
                         initialization="init.mp4" media="$Number$.m4s"/>
      </Representation>
    </AdaptationSet>
    <AdaptationSet mimeType="audio/mp4" contentType="audio">
      <Representation id="a0" bandwidth="64000" codecs="mp4a.40.2">
        <SegmentList timescale="1000" duration="2000">
          <Initialization sourceURL="a/init.mp4"/>
          <SegmentURL media="a/1.m4s"/>
        </SegmentList>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`

	p := parseMPD(t, raw)
	w := baseURLWatcher("https://origin.test/live/manifest.mpd")

	tasks, _ := w.discoverTasks(context.Background(), p, time.Now(), nil, nil, nil)
	byRep := tasksByRep(tasks)

	v0 := byRep["v0"]
	if len(v0) == 0 || v0[0].SegNo != 1 {
		t.Fatalf("v0 tasks = %d, want segment 1 first", len(v0))
	}
	if got, want := v0[0].URL, "https://a.test/v0/1.m4s"; got != want {
		t.Errorf("v0 URL = %q, want %q", got, want)
	}
	if got, want := v0[0].FallbackURLs, []string{"https://c.test/v0/1.m4s"}; !slices.Equal(got, want) {
		t.Errorf("v0 FallbackURLs = %q, want %q", got, want)
	}

	a0 := byRep["a0"]
	if len(a0) != 1 {
		t.Fatalf("a0 has %d tasks, want 1", len(a0))
	}
	if got, want := a0[0].URL, "https://a.test/a/1.m4s"; got != want {
		t.Errorf("a0 URL = %q, want %q", got, want)
	}
	if got, want := a0[0].FallbackURLs, []string{"https://b.test/a/1.m4s"}; !slices.Equal(got, want) {
		t.Errorf("a0 FallbackURLs = %q, want %q", got, want)
	}
}
