package mpd

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	mp4 "github.com/abema/go-mp4"
)

const addressingMPDURL = "https://o.test/live/manifest.mpd"

// addressingNow is the instant every case is evaluated at.
var addressingNow = time.Date(2026, 1, 1, 0, 0, 10, 0, time.UTC)

// addressingMPD wraps period, the inside of one Period, in an MPD of type
// typ with mpdAttrs on its root.
func addressingMPD(typ, mpdAttrs, period string) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="%s" minBufferTime="PT2S" %s>
  <Period id="p0" duration="PT4S">
%s
  </Period>
</MPD>`, typ, mpdAttrs, period)
}

// liveAddressingMPD wraps period, the inside of one Period with no end, in
// a dynamic MPD with mpdAttrs on its root.
func liveAddressingMPD(mpdAttrs, period string) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic" minBufferTime="PT2S" %s>
  <Period id="p0" start="PT0S">
%s
  </Period>
</MPD>`, mpdAttrs, period)
}

// firstAddressing is the Addressing of the first Representation of the
// first AdaptationSet of raw.
func firstAddressing(t *testing.T, raw string) *Addressing {
	t.Helper()
	p, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	period := p.Periods[0]
	as := period.AdaptationSets[0]
	return p.Addressing(addressingMPDURL, period, as, as.Representations[0])
}

func segmentURLs(segs []Segment) []string {
	var out []string
	for _, s := range segs {
		out = append(out, s.Media.URL)
	}
	return out
}

func TestAddressing(t *testing.T) {
	tests := []struct {
		name  string
		raw   string
		check func(t *testing.T, a *Addressing)
	}{
		{
			name: "rep relative BaseURL stacks on the AdaptationSet's",
			raw: addressingMPD("static", `mediaPresentationDuration="PT4S"`, `
    <AdaptationSet mimeType="video/mp4">
      <BaseURL>video/</BaseURL>
      <Representation id="v0" bandwidth="1">
        <BaseURL>v0/</BaseURL>
        <SegmentTemplate timescale="1" duration="2" startNumber="1"
                         initialization="init.mp4" media="$Number$.m4s"/>
      </Representation>
    </AdaptationSet>`),
			check: func(t *testing.T, a *Addressing) {
				if a.Scheme() != SchemeTemplate {
					t.Fatalf("Scheme = %d, want SchemeTemplate", a.Scheme())
				}
				init, ok := a.Init()
				if !ok || init.URL != "https://o.test/live/video/v0/init.mp4" {
					t.Errorf("Init = %+v, %v; want https://o.test/live/video/v0/init.mp4", init, ok)
				}
				segs, truncated := a.Segments(addressingNow)
				want := []string{"https://o.test/live/video/v0/1.m4s", "https://o.test/live/video/v0/2.m4s"}
				if got := segmentURLs(segs); !slices.Equal(got, want) || truncated {
					t.Errorf("Segments = %q, %v; want %q, false", got, truncated, want)
				}
			},
		},
		{
			name: "SegmentList applies the AdaptationSet BaseURL once",
			raw: addressingMPD("static", `mediaPresentationDuration="PT4S"`, `
    <AdaptationSet mimeType="audio/mp4">
      <BaseURL>audio/</BaseURL>
      <Representation id="a0" bandwidth="1">
        <SegmentList timescale="1000" duration="2000" startNumber="7">
          <Initialization sourceURL="init.mp4" range="0-99"/>
          <SegmentURL media="1.m4s"/>
          <SegmentURL media="2.m4s" mediaRange="100-199"/>
        </SegmentList>
      </Representation>
    </AdaptationSet>`),
			check: func(t *testing.T, a *Addressing) {
				if a.Scheme() != SchemeList {
					t.Fatalf("Scheme = %d, want SchemeList", a.Scheme())
				}
				init, ok := a.Init()
				if !ok || init.URL != "https://o.test/live/audio/init.mp4" || init.Range != (ByteRange{0, 99}) {
					t.Errorf("Init = %+v, %v; want https://o.test/live/audio/init.mp4 bytes 0-99", init, ok)
				}
				segs, _ := a.Segments(addressingNow)
				if len(segs) != 2 {
					t.Fatalf("Segments = %d, want 2", len(segs))
				}
				if segs[0].Number != 7 || segs[0].Media.URL != "https://o.test/live/audio/1.m4s" {
					t.Errorf("segment 0 = %+v, want number 7 at https://o.test/live/audio/1.m4s", segs[0])
				}
				if segs[1].Number != 8 || segs[1].Media.URL != "https://o.test/live/audio/2.m4s" ||
					segs[1].Media.Range != (ByteRange{100, 199}) {
					t.Errorf("segment 1 = %+v, want number 8 at https://o.test/live/audio/2.m4s bytes 100-199", segs[1])
				}
				if top, ok := a.HighestListed(addressingNow); !ok || top != 8 {
					t.Errorf("HighestListed = %d, %v; want 8, true", top, ok)
				}
			},
		},
		{
			name: "SegmentBase applies the AdaptationSet BaseURL once",
			raw: addressingMPD("static", `mediaPresentationDuration="PT4S"`, `
    <AdaptationSet mimeType="video/mp4">
      <BaseURL>video.mp4</BaseURL>
      <Representation id="v0" bandwidth="1">
        <SegmentBase timescale="90000" indexRange="200-300">
          <Initialization range="0-199"/>
        </SegmentBase>
      </Representation>
    </AdaptationSet>`),
			check: func(t *testing.T, a *Addressing) {
				if a.Scheme() != SchemeBase {
					t.Fatalf("Scheme = %d, want SchemeBase", a.Scheme())
				}
				idx, ok := a.Index()
				if !ok || idx.URL != "https://o.test/live/video.mp4" || idx.Range != (ByteRange{200, 300}) {
					t.Errorf("Index = %+v, %v; want https://o.test/live/video.mp4 bytes 200-300", idx, ok)
				}
				init, ok := a.Init()
				if !ok || init.URL != "https://o.test/live/video.mp4" || init.Range != (ByteRange{0, 199}) {
					t.Errorf("Init = %+v, %v; want https://o.test/live/video.mp4 bytes 0-199", init, ok)
				}
				if _, ok := a.HighestListed(addressingNow); ok {
					t.Error("HighestListed reports a number for a SegmentBase")
				}
			},
		},
		{
			name: "Period alternatives become fallbacks",
			raw: strings.Replace(addressingMPD("static", `mediaPresentationDuration="PT4S"`, `
    <AdaptationSet mimeType="video/mp4">
      <Representation id="v0" bandwidth="1">
        <SegmentTemplate timescale="1" duration="2" startNumber="1"
                         initialization="init.mp4" media="$Number$.m4s"/>
      </Representation>
    </AdaptationSet>`), `<Period id="p0" duration="PT4S">`, `<Period id="p0" duration="PT4S">
    <BaseURL>https://a.test/</BaseURL>
    <BaseURL>https://b.test/</BaseURL>`, 1),
			check: func(t *testing.T, a *Addressing) {
				segs, _ := a.Segments(addressingNow)
				if len(segs) == 0 {
					t.Fatal("no segments")
				}
				if got := segs[0].Media; got.URL != "https://a.test/1.m4s" ||
					!slices.Equal(got.Fallbacks, []string{"https://b.test/1.m4s"}) {
					t.Errorf("segment 1 at %+v, want https://a.test/1.m4s falling back to https://b.test/1.m4s", got)
				}
			},
		},
		{
			name: "a base without a trailing slash has its last segment replaced",
			raw: addressingMPD("static", `mediaPresentationDuration="PT4S"`, `
    <AdaptationSet mimeType="video/mp4">
      <BaseURL>video</BaseURL>
      <Representation id="v0" bandwidth="1">
        <SegmentTemplate timescale="1" duration="2" startNumber="1"
                         initialization="init.mp4" media="$Number$.m4s"/>
      </Representation>
    </AdaptationSet>`),
			check: func(t *testing.T, a *Addressing) {
				segs, _ := a.Segments(addressingNow)
				if len(segs) == 0 || segs[0].Media.URL != "https://o.test/live/1.m4s" {
					t.Errorf("Segments = %q, want https://o.test/live/1.m4s first", segmentURLs(segs))
				}
			},
		},
		{
			name: "dynamic template lists the live window at now",
			raw: liveAddressingMPD(`availabilityStartTime="2026-01-01T00:00:02Z"`, `
    <AdaptationSet mimeType="video/mp4">
      <Representation id="v0" bandwidth="1">
        <SegmentTemplate timescale="1" duration="2" startNumber="1"
                         initialization="init.mp4" media="$Number$.m4s"/>
      </Representation>
    </AdaptationSet>`),
			check: func(t *testing.T, a *Addressing) {
				segs, _ := a.Segments(addressingNow)
				if len(segs) != 4 {
					t.Fatalf("Segments = %d, want 4 (8s at 2s each, none in progress)", len(segs))
				}
				top, ok := a.HighestListed(addressingNow)
				if !ok || top != segs[len(segs)-1].Number {
					t.Errorf("HighestListed = %d, %v; want %d, true", top, ok, segs[len(segs)-1].Number)
				}
			},
		},
		{
			name: "SegmentBase with no BaseURL anywhere has no index",
			raw: addressingMPD("static", `mediaPresentationDuration="PT4S"`, `
    <AdaptationSet mimeType="video/mp4">
      <Representation id="v0" bandwidth="1">
        <SegmentBase timescale="90000" indexRange="200-300"/>
      </Representation>
    </AdaptationSet>`),
			check: func(t *testing.T, a *Addressing) {
				if idx, ok := a.Index(); ok {
					t.Errorf("Index = %+v, want none: the manifest's own URL is not the file", idx)
				}
				if init, ok := a.Init(); ok {
					t.Errorf("Init = %+v, want none", init)
				}
			},
		},
		{
			name: "timescale and presentationTimeOffset are inherited from the AdaptationSet",
			raw: addressingMPD("static", `mediaPresentationDuration="PT4S"`, `
    <AdaptationSet mimeType="video/mp4">
      <SegmentTemplate timescale="90000" presentationTimeOffset="180000" duration="180000"/>
      <Representation id="v0" bandwidth="1">
        <SegmentTemplate initialization="init.mp4" media="$Number$.m4s"/>
      </Representation>
    </AdaptationSet>`),
			check: func(t *testing.T, a *Addressing) {
				want := Timing{Timescale: 90000, PresentationTimeOffset: 180000, StartNumber: 1, Duration: 180000}
				if got := a.Timing(); got != want {
					t.Errorf("Timing = %+v, want %+v", got, want)
				}
				if got := a.Timing().OffsetSeconds(); got != 2 {
					t.Errorf("OffsetSeconds = %v, want 2", got)
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.check(t, firstAddressing(t, tc.raw))
		})
	}
}

// A SegmentBase's sidx lists its subsegments in order; the gateway numbers
// them from 1 and addresses each by its bytes in the one file.
func TestIndexedSegmentsNumbersFromOne(t *testing.T) {
	sizes := []uint32{100, 200, 150}
	refs := make([]mp4.SidxReference, 0, len(sizes))
	for _, s := range sizes {
		refs = append(refs, mp4.SidxReference{
			ReferencedSize: s, SubsegmentDuration: 180000, StartsWithSAP: true, SAPType: 1,
		})
	}
	var payload bytes.Buffer
	sidx := &mp4.Sidx{Timescale: 90000, ReferenceCount: uint16(len(refs)), References: refs}
	if _, err := mp4.Marshal(&payload, sidx, mp4.Context{}); err != nil {
		t.Fatalf("marshal sidx: %v", err)
	}
	box := binary.BigEndian.AppendUint32(nil, uint32(8+payload.Len()))
	box = append(box, 's', 'i', 'd', 'x')
	box = append(box, payload.Bytes()...)

	const idxStart = 500
	idxEnd := uint64(idxStart + len(box) - 1)
	raw := addressingMPD("static", `mediaPresentationDuration="PT4S"`, fmt.Sprintf(`
    <AdaptationSet mimeType="video/mp4">
      <Representation id="v0" bandwidth="1">
        <BaseURL>video.mp4</BaseURL>
        <SegmentBase timescale="90000" indexRange="%d-%d"/>
      </Representation>
    </AdaptationSet>`, idxStart, idxEnd))

	segs, err := firstAddressing(t, raw).IndexedSegments(box)
	if err != nil {
		t.Fatalf("IndexedSegments: %v", err)
	}
	if len(segs) != len(sizes) {
		t.Fatalf("got %d segments, want %d", len(segs), len(sizes))
	}
	offset := idxEnd + 1
	for i, s := range segs {
		want := ByteRange{offset, offset + uint64(sizes[i]) - 1}
		if s.Number != uint64(i+1) || s.Media.Range != want || s.Timescale != 90000 || s.Duration != 180000 ||
			s.Media.URL != "https://o.test/live/video.mp4" {
			t.Errorf("segment %d = %+v, want number %d at https://o.test/live/video.mp4 bytes %d-%d, 180000/90000",
				i, s, i+1, want.Start, want.End)
		}
		offset += uint64(sizes[i])
	}
}

// SegmentLocation locates a segment by what Segments named it with, as
// Segments locates it, without the MPD listing the others: a $Time$
// template needs its time, a SegmentList its number, and a SegmentBase the
// range its index gave.
func TestSegmentLocationMatchesSegments(t *testing.T) {
	for _, tc := range []struct{ name, raw string }{
		{"number template", addressingMPD("static", `mediaPresentationDuration="PT4S"`, `
    <AdaptationSet mimeType="video/mp4">
      <BaseURL>https://a.test/v/</BaseURL><BaseURL>https://b.test/v/</BaseURL>
      <SegmentTemplate timescale="1" duration="2" startNumber="5" initialization="init.mp4" media="$RepresentationID$/$Number%05d$.m4s"/>
      <Representation id="v0" bandwidth="1"/>
    </AdaptationSet>`)},
		{"time template", addressingMPD("static", `mediaPresentationDuration="PT4S"`, `
    <AdaptationSet mimeType="video/mp4">
      <SegmentTemplate timescale="10" startNumber="1" initialization="init.mp4" media="t-$Time$.m4s">
        <SegmentTimeline><S t="100" d="20"/><S d="20"/></SegmentTimeline>
      </SegmentTemplate>
      <Representation id="v0" bandwidth="1"/>
    </AdaptationSet>`)},
		{"segment list", addressingMPD("static", `mediaPresentationDuration="PT4S"`, `
    <AdaptationSet mimeType="video/mp4">
      <Representation id="v0" bandwidth="1">
        <SegmentList timescale="1" duration="2" startNumber="3">
          <Initialization sourceURL="init.mp4"/>
          <SegmentURL media="a.m4s"/><SegmentURL media="b.m4s" mediaRange="10-19"/>
        </SegmentList>
      </Representation>
    </AdaptationSet>`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := firstAddressing(t, tc.raw)
			segs, _ := a.Segments(addressingNow)
			if len(segs) != 2 {
				t.Fatalf("Segments = %+v, want 2", segs)
			}
			for _, s := range segs {
				got, ok := a.SegmentLocation(s.Number, s.Time, ByteRange{})
				if !ok || got.URL != s.Media.URL || got.Range != s.Media.Range || !slices.Equal(got.Fallbacks, s.Media.Fallbacks) {
					t.Errorf("SegmentLocation(%d, %d) = %+v, %v; want %+v", s.Number, s.Time, got, ok, s.Media)
				}
			}
		})
	}

	list := firstAddressing(t, addressingMPD("static", `mediaPresentationDuration="PT4S"`, `
    <AdaptationSet mimeType="video/mp4">
      <Representation id="v0" bandwidth="1">
        <SegmentList timescale="1" duration="2" startNumber="3"><SegmentURL media="a.m4s"/></SegmentList>
      </Representation>
    </AdaptationSet>`))
	for _, n := range []uint64{2, 4} {
		if got, ok := list.SegmentLocation(n, 0, ByteRange{}); ok {
			t.Errorf("SegmentList SegmentLocation(%d) = %+v, want none: it lists 3 only", n, got)
		}
	}

	base := firstAddressing(t, addressingMPD("static", `mediaPresentationDuration="PT4S"`, `
    <AdaptationSet mimeType="video/mp4">
      <Representation id="v0" bandwidth="1">
        <BaseURL>video.mp4</BaseURL>
        <SegmentBase timescale="90000" indexRange="500-599"/>
      </Representation>
    </AdaptationSet>`))
	r := ByteRange{600, 699}
	if got, ok := base.SegmentLocation(1, 0, r); !ok || got.URL != "https://o.test/live/video.mp4" || got.Range != r {
		t.Errorf("SegmentBase SegmentLocation = %+v, %v; want video.mp4 bytes 600-699", got, ok)
	}
	if got, ok := base.SegmentLocation(1, 0, ByteRange{}); ok {
		t.Errorf("SegmentBase SegmentLocation with no range = %+v, want none", got)
	}
}

// A live SegmentTemplate@duration lists the segments of the window that
// ends at now: as the wall clock passes timeShiftBufferDepth, the oldest
// numbers leave it and new ones join at the live edge once they end.
func TestDynamicDurationWindowFollowsLiveEdge(t *testing.T) {
	a := firstAddressing(t, liveAddressingMPD(
		`availabilityStartTime="2026-01-01T00:00:00Z" timeShiftBufferDepth="PT6S"`, `
    <AdaptationSet mimeType="video/mp4">
      <Representation id="v0" bandwidth="1">
        <SegmentTemplate timescale="1" duration="2" startNumber="5"
                         initialization="init.mp4" media="$Number$.m4s"/>
      </Representation>
    </AdaptationSet>`))
	ast := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		elapsed time.Duration
		want    []uint64
	}{
		{time.Second, nil},
		{3 * time.Second, []uint64{5}},
		{10 * time.Second, []uint64{7, 8, 9}},
		{30 * time.Second, []uint64{17, 18, 19}},
	} {
		now := ast.Add(tc.elapsed)
		segs, _ := a.Segments(now)
		var got []uint64
		for _, s := range segs {
			got = append(got, s.Number)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("at AST+%v Segments = %v, want %v", tc.elapsed, got, tc.want)
		}
		if len(tc.want) == 0 {
			if top, ok := a.HighestListed(now); ok {
				t.Errorf("at AST+%v HighestListed = %d, want none", tc.elapsed, top)
			}
		} else if top, ok := a.HighestListed(now); !ok || top != tc.want[len(tc.want)-1] {
			t.Errorf("at AST+%v HighestListed = %d, %v; want %d", tc.elapsed, top, ok, tc.want[len(tc.want)-1])
		}
	}
}
