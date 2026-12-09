package mpd

import (
	"testing"
	"time"
)

// A SegmentTemplate or SegmentList that declares no @timescale is in
// timescale 1 (ISO/IEC 23009-1, SegmentBase@timescale), and a level that
// declares none takes its AdaptationSet's. Every segment the addressing names
// carries the timescale its Duration is in: a 0 leaves ingest no way to
// convert it.
func TestAbsentTimescaleDefaultsToOne(t *testing.T) {
	tests := []struct {
		name   string
		typ    string
		as     string
		wantTS uint64
		wantN  int
	}{
		{
			name: "SegmentTemplate@duration with $Number$",
			typ:  "static",
			as: `<AdaptationSet mimeType="video/mp4">
        <Representation id="v0" bandwidth="1">
          <SegmentTemplate duration="2" initialization="init.mp4" media="$Number$.m4s"/>
        </Representation>
      </AdaptationSet>`,
			wantTS: 1, wantN: 2,
		},
		{
			name: "SegmentTemplate with a SegmentTimeline",
			typ:  "static",
			as: `<AdaptationSet mimeType="video/mp4">
        <Representation id="v0" bandwidth="1">
          <SegmentTemplate initialization="init.mp4" media="$Time$.m4s">
            <SegmentTimeline><S t="0" d="2" r="1"/></SegmentTimeline>
          </SegmentTemplate>
        </Representation>
      </AdaptationSet>`,
			wantTS: 1, wantN: 2,
		},
		{
			name: "template on the AdaptationSet without timescale, Representation overrides media",
			typ:  "static",
			as: `<AdaptationSet mimeType="video/mp4">
        <SegmentTemplate duration="2" initialization="init.mp4"/>
        <Representation id="v0" bandwidth="1">
          <SegmentTemplate media="$Number$.m4s"/>
        </Representation>
      </AdaptationSet>`,
			wantTS: 1, wantN: 2,
		},
		{
			name: "inherited timescale is not overridden by the default",
			typ:  "static",
			as: `<AdaptationSet mimeType="video/mp4">
        <SegmentTemplate timescale="90000" duration="180000" initialization="init.mp4"/>
        <Representation id="v0" bandwidth="1">
          <SegmentTemplate media="$Number$.m4s"/>
        </Representation>
      </AdaptationSet>`,
			wantTS: 90000, wantN: 2,
		},
		{
			name: "Representation timescale wins over an AdaptationSet without one",
			typ:  "static",
			as: `<AdaptationSet mimeType="video/mp4">
        <SegmentTemplate duration="2" initialization="init.mp4"/>
        <Representation id="v0" bandwidth="1">
          <SegmentTemplate timescale="1000" duration="2000" media="$Number$.m4s"/>
        </Representation>
      </AdaptationSet>`,
			wantTS: 1000, wantN: 2,
		},
		{
			name: "SegmentList without timescale",
			typ:  "static",
			as: `<AdaptationSet mimeType="video/mp4">
        <Representation id="v0" bandwidth="1">
          <SegmentList duration="2"><SegmentURL media="a.m4s"/><SegmentURL media="b.m4s"/></SegmentList>
        </Representation>
      </AdaptationSet>`,
			wantTS: 1, wantN: 2,
		},
		// A SegmentBase lists its segments from its index, in the sidx's
		// timescale; only Timing reads its own.
		{
			name: "SegmentBase without timescale",
			typ:  "static",
			as: `<AdaptationSet mimeType="video/mp4">
        <Representation id="v0" bandwidth="1">
          <BaseURL>v.mp4</BaseURL>
          <SegmentBase indexRange="200-300"/>
        </Representation>
      </AdaptationSet>`,
			wantTS: 1,
		},
		{
			name: "SegmentBase inherits the AdaptationSet's timescale, not the default",
			typ:  "static",
			as: `<AdaptationSet mimeType="video/mp4">
        <SegmentBase timescale="90000"/>
        <Representation id="v0" bandwidth="1">
          <BaseURL>v.mp4</BaseURL>
          <SegmentBase indexRange="200-300"/>
        </Representation>
      </AdaptationSet>`,
			wantTS: 90000,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := firstAddressing(t, addressingMPD(tc.typ, `mediaPresentationDuration="PT4S"`, tc.as))
			if got := a.Timing().Timescale; got != tc.wantTS {
				t.Errorf("Timing().Timescale = %d, want %d", got, tc.wantTS)
			}
			segs, _ := a.Segments(time.Now())
			if len(segs) != tc.wantN {
				t.Fatalf("Segments = %d, want %d: %+v", len(segs), tc.wantN, segs)
			}
			for _, s := range segs {
				if uint64(s.Timescale) != tc.wantTS || s.Duration == 0 {
					t.Errorf("segment %d: Duration %d @%d, want a duration @%d", s.Number, s.Duration, s.Timescale, tc.wantTS)
				}
			}
		})
	}
}
