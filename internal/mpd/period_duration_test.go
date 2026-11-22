package mpd

import (
	"testing"
)

// A static Period that does not declare @duration still has one: the gap to
// the next Period's start, or for the last Period what remains of
// mediaPresentationDuration (ISO/IEC 23009-1 5.3.2.1). ffmpeg and Bento4
// both write duration-based templates this way, and a template that counts
// segments from the Period's length must not find none.
func TestStaticDurationTemplateCountsUndeclaredPeriodDuration(t *testing.T) {
	const tmpl = `<AdaptationSet mimeType="video/mp4">
      <Representation id="v0" bandwidth="1">
        <SegmentTemplate timescale="1000" duration="2000" startNumber="1" media="$Number$.m4s"/>
      </Representation>
    </AdaptationSet>`
	raw := `<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" minBufferTime="PT2S" mediaPresentationDuration="PT20S">
  <Period id="p0" start="PT0S">` + tmpl + `</Period>
  <Period id="p1" start="PT6S">` + tmpl + `</Period>
</MPD>`
	p, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	for i, want := range []int{3, 7} {
		period := p.Periods[i]
		as := period.AdaptationSets[0]
		segs, _ := p.Addressing(addressingMPDURL, period, as, as.Representations[0]).Segments(addressingNow)
		if len(segs) != want {
			t.Errorf("period %s: %d segments, want %d", period.ID, len(segs), want)
		}
	}
}
