package manifest

import (
	"strings"
	"testing"

	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/index/indextest"
)

// An AdaptationSet the gateway does not publish takes its ContentProtection
// with it. Otherwise its KID lands on the next AdaptationSet that shares the
// schemeIdUri, and a player asks for the wrong key.
func TestDroppedAdaptationSetDoesNotLendItsContentProtection(t *testing.T) {
	const droppedKID = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	const keptKID = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	raw := `<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" xmlns:cenc="urn:mpeg:cenc:2013" type="static"
     mediaPresentationDuration="PT6S" minBufferTime="PT2S"
     profiles="urn:mpeg:dash:profile:isoff-on-demand:2011">
  <Period id="p0">
    <AdaptationSet id="1" mimeType="video/mp4" contentType="video">
      <ContentProtection schemeIdUri="urn:mpeg:dash:mp4protection:2011" value="cenc" cenc:default_KID="` + droppedKID + `"/>
      <Representation id="v0" bandwidth="800000" codecs="avc1.64001f" width="640" height="360">
        <SegmentList timescale="90000" duration="360000" startNumber="1">
          <Initialization sourceURL="init.mp4"/>
          <SegmentURL media="seg-1.m4s"/>
        </SegmentList>
      </Representation>
    </AdaptationSet>
    <AdaptationSet id="2" mimeType="audio/mp4" contentType="audio">
      <ContentProtection schemeIdUri="urn:mpeg:dash:mp4protection:2011" value="cenc" cenc:default_KID="` + keptKID + `"/>
      <Representation id="a0" bandwidth="128000" codecs="mp4a.40.2">
        <SegmentTemplate timescale="90000" duration="360000" startNumber="1"
                         initialization="init.mp4" media="$Number$.m4s"/>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`

	ci := index.NewChannelIndex(index.PublishAVBarrier, index.Retention{})
	indextest.Publish(t, ci, indextest.Segs(index.RepRef{PeriodID: "p0", ASID: "1", RepID: "a0", MediaType: index.MediaAudio}, index.SegmentState{
		SegNo: 1, StartPTS: 0, EndPTS: 360000, Timescale: 90000, Path: "/data/ch/a0/1.m4s",
	})...)

	xml := generateOrFail(t, raw, ci.Snapshot())

	if !strings.Contains(xml, keptKID) {
		t.Errorf("output lost the published AdaptationSet's KID:\n%s", xml)
	}
	if strings.Contains(xml, droppedKID) {
		t.Errorf("output carries the KID of an AdaptationSet it does not publish:\n%s", xml)
	}
}

// Ingest stores a SegmentBase representation as numbered segments 1..N, so
// the gateway serves it like any other: a gateway SegmentTemplate with a
// timeline of what is stored. The origin's single file and its byte ranges
// are the origin's business and must not reach a player.
func TestSegmentBaseRepresentationIsServedWithATimeline(t *testing.T) {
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
