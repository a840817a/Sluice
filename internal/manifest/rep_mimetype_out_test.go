package manifest

import (
	"strings"
	"testing"
)

// An origin that gives mimeType only on its Representations (ffmpeg's DASH
// muxer) must not be served with an empty AdaptationSet mimeType: Shaka
// rejects the stream (error 4004) and nothing plays.
func TestRepresentationMimeTypeIsServedOnTheAdaptationSet(t *testing.T) {
	raw := `<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT6S" minBufferTime="PT2S" profiles="urn:mpeg:dash:profile:isoff-live:2011">
  <Period id="p0">
    <AdaptationSet id="0" contentType="video">
      <Representation id="v0" mimeType="video/mp4" codecs="avc1.64001e" bandwidth="790142" width="640" height="360">
        <SegmentTemplate timescale="90000" duration="180000" initialization="init.mp4" media="$Number$.m4s" startNumber="1"/>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`
	xml := generateOrFail(t, raw, publishedIndex(t, 90000, 180000, 1, 2, 3))
	if !strings.Contains(xml, `<AdaptationSet mimeType="video/mp4"`) {
		t.Errorf("served AdaptationSet does not carry the Representation's mimeType:\n%s", xml)
	}
}
