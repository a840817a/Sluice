package dashingest

import (
	"path/filepath"
	"testing"

	"github.com/a840817a/sluice/internal/index"
	imdp "github.com/a840817a/sluice/internal/mpd"
	"github.com/a840817a/sluice/internal/store"
)

// The DASH parser and the segment index each name media types in their own
// vocabulary, and the DASH ingest path converts between them with a plain
// string(as.MediaType) — see discovery.go and watcher.go. Nothing makes the two
// agree at compile time, and a divergence would not fail loudly: the index's A/V
// barrier (barrier.go) would stop recognising a track type, fall into its
// single-track-type path, and publish video and audio without cross-track
// gating. Playback would drift out of sync with a fully green test suite.
//
// The test lives here because this is the package that performs the conversion
// (discovery.go's string(as.MediaType)), not merely one that imports both
// vocabularies — channel, httpapi and manifest do that too. If the conversion
// ever moves, this test should follow it.
func TestMediaTypeConstantsMatchMPD(t *testing.T) {
	for _, tc := range []struct {
		name  string
		dash  imdp.MediaType
		index string
	}{
		{"video", imdp.MediaVideo, index.MediaVideo},
		{"audio", imdp.MediaAudio, index.MediaAudio},
		{"text", imdp.MediaText, index.MediaText},
	} {
		if string(tc.dash) != tc.index {
			t.Errorf("%s: mpd.Media%s = %q but index.Media%s = %q — the A/V barrier keys on the index value and would silently stop gating",
				tc.name, tc.name, string(tc.dash), tc.name, tc.index)
		}
	}
}

// A subtitle AdaptationSet that names its type only through its
// Representations' codecs is planned as text, so its segments are stored in
// a text_ directory rather than an unknown_ one.
func TestCodecsOnlySubtitlesArePlannedAsText(t *testing.T) {
	raw := `<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" minBufferTime="PT2S" mediaPresentationDuration="PT4S">
  <Period id="p0">
    <AdaptationSet mimeType="application/mp4" lang="en">
      <Representation id="sub" bandwidth="1" codecs="stpp">
        <SegmentTemplate timescale="1000" duration="2000" initialization="init.mp4" media="$Number$.m4s"/>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`
	p, err := imdp.Parse([]byte(raw))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	tasks := planMPD(planInput{mpd: p, mpdURL: "https://origin.example.com/m.mpd", channelID: "ch1", now: planNow}).tasks
	if len(tasks) == 0 {
		t.Fatal("no tasks planned")
	}
	for _, task := range tasks {
		loc := store.RepLocation{DataDir: "/data", ChannelID: task.ChannelID, PeriodID: task.PeriodID,
			MediaType: task.MediaType, ASID: task.ASID, RepID: task.RepID}
		if got := filepath.Base(loc.ASDir()); got != "text_0" {
			t.Errorf("segment %d stored under %q, want text_0", task.SegNo, got)
		}
	}
}
