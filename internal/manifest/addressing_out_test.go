package manifest

import (
	"strings"
	"testing"
)

// Ingest stores a SegmentBase representation as numbered segments 1..N, so
// the gateway serves it like any other: a gateway SegmentTemplate with a
// timeline of what is stored. The origin's single file and its byte ranges
// are the origin's business and must not reach a player.
func TestSegmentBaseRepresentationIsServedWithATimeline(t *testing.T) {
	t.Skip("W3-2 step 1")
	const raw = `<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static"
     mediaPresentationDuration="PT6S" minBufferTime="PT2S"
     profiles="urn:mpeg:dash:profile:isoff-on-demand:2011">
  <Period id="p0">
    <AdaptationSet id="1" mimeType="video/mp4" contentType="video">
      <Representation id="v0" bandwidth="800000" codecs="avc1.64001f" width="640" height="360">
        <BaseURL>video.mp4</BaseURL>
        <SegmentBase timescale="90000" indexRange="200-300">
          <Initialization range="0-199"/>
        </SegmentBase>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`

	xml := generateOrFail(t, raw, publishedIndex(t, 90000, 180000, 1, 2, 3))

	for _, want := range []string{"<SegmentTemplate", "<SegmentTimeline", `startNumber="1"`} {
		if !strings.Contains(xml, want) {
			t.Errorf("output has no %s:\n%s", want, xml)
		}
	}
	if strings.Contains(xml, "video.mp4") {
		t.Errorf("output leaks the origin file:\n%s", xml)
	}
}

// Stored segment times are in the timescale ingest recorded for them, so the
// timeline the gateway serves must be in that timescale, whatever the origin
// template said or left out.
func TestServedTimelineIsInTheRecordedTimescale(t *testing.T) {
	t.Skip("W3-2 step 1")
	const origin = `<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static"
     mediaPresentationDuration="PT6S" minBufferTime="PT2S"
     profiles="urn:mpeg:dash:profile:isoff-live:2011">
  <Period id="p0" duration="PT6S">
    <AdaptationSet id="1" mimeType="video/mp4" contentType="video">
      <Representation id="v0" bandwidth="800000" codecs="avc1.64001f" width="640" height="360">
        <SegmentTemplate TIMESCALE startNumber="1"
                         initialization="init.mp4" media="$Number$.m4s"/>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`

	t.Run("origin template in another timescale", func(t *testing.T) {
		raw := strings.Replace(origin, "TIMESCALE", `timescale="1000" duration="2000"`, 1)
		xml := generateOrFail(t, raw, publishedIndex(t, 90000, 180000, 1, 2, 3))

		if !strings.Contains(xml, `timescale="90000"`) {
			t.Errorf("output is not in the recorded timescale 90000:\n%s", xml)
		}
		if strings.Contains(xml, `timescale="1000"`) {
			t.Errorf("output still announces the origin timescale 1000:\n%s", xml)
		}
	})

	t.Run("origin template without a timescale", func(t *testing.T) {
		raw := strings.Replace(origin, "TIMESCALE", `duration="2"`, 1)
		xml := generateOrFail(t, raw, publishedIndex(t, 90000, 180000, 1, 2, 3))

		if !strings.Contains(xml, "<SegmentTimeline") {
			t.Errorf("output has no SegmentTimeline:\n%s", xml)
		}
		if !strings.Contains(xml, `timescale="90000"`) {
			t.Errorf("output is not in the recorded timescale 90000:\n%s", xml)
		}
	})
}
