package dashingest

import (
	"fmt"
)

// mixedAddressingMPD is one AdaptationSet whose representation t0 uses a
// SegmentTemplate and b0 a SegmentBase over sbURL, followed by an audio
// AdaptationSet that must not share its init list.
func mixedAddressingMPD(sbURL string, idxStart, idxEnd uint64) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static"
     mediaPresentationDuration="PT4S" minBufferTime="PT2S">
  <Period id="p0" duration="PT4S">
    <AdaptationSet mimeType="video/mp4" contentType="video">
      <Representation id="t0" bandwidth="800000" codecs="avc1.64001f" width="640" height="360">
        <SegmentTemplate timescale="1000" duration="2000" startNumber="1"
                         initialization="t0/init.mp4" media="t0/$Number$.m4s"/>
      </Representation>
      <Representation id="b0" bandwidth="400000" codecs="avc1.64001f" width="320" height="180">
        <BaseURL>%s</BaseURL>
        <SegmentBase timescale="90000" indexRange="%d-%d">
          <Initialization range="0-%d"/>
        </SegmentBase>
      </Representation>
    </AdaptationSet>
    <AdaptationSet mimeType="audio/mp4" contentType="audio">
      <Representation id="a0" bandwidth="64000" codecs="mp4a.40.2">
        <SegmentTemplate timescale="1000" duration="2000" startNumber="1"
                         initialization="a0/init.mp4" media="a0/$Number$.m4s"/>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`, sbURL, idxStart, idxEnd, sbInitSize-1)
}
