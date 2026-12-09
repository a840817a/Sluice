package channel

import (
	"encoding/json"
	"testing"

	gocfg "github.com/a840817a/sluice/internal/config"
)

func healthJSON(t *testing.T, h Health) string {
	t.Helper()
	raw, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// The health JSON is read by players and by tools outside this repository, so
// its keys are written out here rather than derived from the types.
func TestHealthShape(t *testing.T) {
	m := newTestManager(t, gocfg.Config{})

	// A channel that is not running: the defaults, no DRM system and no periods.
	const stopped = `{"channel_id":"gone","running":false,"source_type":"dash","manifest_url":"/v1/channels/gone/manifest.mpd","drm":{"playready":false,"widevine":false}}`
	if got := healthJSON(t, m.Health("gone")); got != stopped {
		t.Errorf("not running:\n got %s\nwant %s", got, stopped)
	}

	// statusIndex ends with AdaptationSets that hold no representation yet:
	// they are reported, with "reps":{} rather than null. It has no origin
	// MPD, so it serves no DRM system.
	rt := completeRuntime(t, "ch1", Config{SourceURL: "http://x/live.mpd", Title: "T"}, withIndex(statusIndex(t)))
	m.mu.Lock()
	m.runtimes["ch1"] = rt
	m.mu.Unlock()
	const running = `{"channel_id":"ch1","title":"T","running":true,"source_type":"dash","manifest_url":"/v1/channels/ch1/manifest.mpd",` +
		`"drm":{"playready":false,"widevine":false},"periods":{` +
		`"p0":{"adaptation_sets":{` +
		`"0":{"media_type":"video","reps":{"v0":{"published":2,"committed":1,"expired":0}}},` +
		`"1":{"media_type":"audio","reps":{"a0":{"published":2,"committed":0,"expired":1}}},` +
		`"2":{"media_type":"audio","reps":{}}}},` +
		`"p1":{"adaptation_sets":{` +
		`"0":{"media_type":"video","reps":{"v0":{"published":0,"committed":1,"expired":0}}},` +
		`"1":{"media_type":"audio","reps":{}}}}}}`
	if got := healthJSON(t, m.Health("ch1")); got != running {
		t.Errorf("running:\n got %s\nwant %s", got, running)
	}
}
