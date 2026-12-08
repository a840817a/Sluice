package manifest

import (
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/index"
	imdp "github.com/a840817a/sluice/internal/mpd"
)

// ServedVODCut says whether a VOD manifest is shortened by a hole, and where
// it ends, by the decision Generate makes: the end it names is the
// mediaPresentationDuration of the manifest Generate writes from the same
// input. Text and untimed Representations never cut it.
func TestServedVODCut(t *testing.T) {
	one := goldenOrigin("static", goldenPeriod("p0", ` start="PT0S"`))
	two := goldenOrigin("static",
		goldenPeriod("p0", ` start="PT0S"`),
		goldenPeriod("p1", ` start="PT10S"`))

	untimedVideo := video("p0", "v0", nos(1, 3, 7, 9))
	untimedVideo.untimed = true

	for _, tc := range []struct {
		name   string
		origin string
		tracks []track
		// wantPeriod is the period the manifest is cut in; "" means no cut.
		wantPeriod string
		wantEnd    time.Duration
	}{
		{"hole in video", one, at(1000,
			video("p0", "v0", nos(1, 3, 7, 9)), audio("p0", "a0", nos(1, 9)), text("p0", "t0", nos(1, 9))),
			"p0", 6 * time.Second},
		{"hole in audio only", one, at(1000,
			video("p0", "v0", nos(1, 9)), audio("p0", "a0", nos(1, 4, 8, 9)), text("p0", "t0", nos(1, 9))),
			"p0", 8 * time.Second},
		{"holes in different Representations end at the first", one, at(1000,
			video("p0", "v0", nos(1, 3, 7, 9)), video("p0", "v1", nos(1, 5, 9, 9)), audio("p0", "a0", nos(1, 9))),
			"p0", 6 * time.Second},
		{"hole in a later period", two, append(
			at(1000, goldenTracks("p0", nos(1, 5))...),
			at(5000, goldenTracks("p1", nos(1, 2, 4, 5))...)...), // far apart in time: the periods are laid out one after another
			"p1", 14 * time.Second},
		{"hole in the first of two periods drops the second", two, append(
			at(1000, goldenTracks("p0", nos(1, 2, 4, 5))...),
			at(1010, goldenTracks("p1", nos(1, 5))...)...),
			"p0", 4 * time.Second},
		{"hole in text only", one, at(1000,
			video("p0", "v0", nos(1, 9)), audio("p0", "a0", nos(1, 9)), text("p0", "t0", nos(1, 3, 7, 9))),
			"", 0},
		{"hole in an untimed Representation only", one, []track{
			untimedVideo, audio("p0", "a0", nos(1, 9)).withBase(1000)},
			"", 0},
		{"no hole", one, at(1000, goldenTracks("p0", nos(1, 9))...), "", 0},
		{"numbers run on across a gap in time", one, at(1000,
			video("p0", "v0", []span{{1, 4, 0}, {5, 9, 180000 * 3}}), audio("p0", "a0", nos(1, 9))), "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := imdp.Parse([]byte(tc.origin))
			if err != nil {
				t.Fatal(err)
			}
			snap := publish(t, index.PublishImmediately, tc.tracks...)
			cfg := holeConfig(ModeVOD)

			cut, ok := ServedVODCut(p, snap, cfg)
			if ok != (tc.wantPeriod != "") || cut.PeriodID != tc.wantPeriod || cut.End != tc.wantEnd {
				t.Fatalf("ServedVODCut = %+v, %v; want period %q ending at %v", cut, ok, tc.wantPeriod, tc.wantEnd)
			}

			// What Generate serves ends where ServedVODCut says.
			out, err := Generate(p, snap, cfg)
			if err != nil {
				t.Fatal(err)
			}
			served, err := imdp.Parse(out)
			if err != nil {
				t.Fatal(err)
			}
			if ok && served.MediaPresentationDuration != cut.End {
				t.Errorf("served mediaPresentationDuration = %v, ServedVODCut ends at %v:\n%s", served.MediaPresentationDuration, cut.End, out)
			}

			// Only a VOD is reported: live and a static source still
			// downloading list a newest or a growing run.
			for _, mode := range []Mode{ModeLive, ModeStaticIngesting, ModeStatic} {
				if got, ok := ServedVODCut(p, snap, holeConfig(mode)); ok {
					t.Errorf("mode %d: ServedVODCut = %+v, want none", mode, got)
				}
			}
		})
	}
}

// withBase is tr starting sec seconds in, as at does.
func (tr track) withBase(sec int64) track {
	tr.base = sec * int64(tr.timescale)
	return tr
}
