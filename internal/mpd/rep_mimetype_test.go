package mpd

import "testing"

// mimeType may be given on the Representation instead of the AdaptationSet
// (ffmpeg's DASH muxer always does this). The Representation keeps it; one
// without its own inherits the AdaptationSet's.
func TestRepresentationMimeTypeIsParsed(t *testing.T) {
	raw := `<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" minBufferTime="PT2S" mediaPresentationDuration="PT4S">
  <Period id="p0">
    <AdaptationSet>
      <Representation id="a0" mimeType="audio/mp4" bandwidth="1">
        <SegmentTemplate timescale="1000" duration="2000" media="$Number$.m4s"/>
      </Representation>
    </AdaptationSet>
    <AdaptationSet mimeType="video/mp4">
      <Representation id="v0" bandwidth="1">
        <SegmentTemplate timescale="1000" duration="2000" media="$Number$.m4s"/>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`
	p, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	audio := p.Periods[0].AdaptationSets[0]
	if got := audio.Representations[0].MimeType; got != "audio/mp4" {
		t.Errorf("Representation mimeType = %q, want audio/mp4", got)
	}
	video := p.Periods[0].AdaptationSets[1]
	if got := video.Representations[0].MimeType; got != "video/mp4" {
		t.Errorf("inherited Representation mimeType = %q, want video/mp4", got)
	}
}
