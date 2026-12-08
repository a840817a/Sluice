package manifest

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/index"
)

// randomTracks is the segments of one fixture input: for each period, a
// video, an audio and maybe a text and an unnamed Representation, each with
// numbers missing and timestamps that may rewind part way.
func randomTracks(rng *rand.Rand, periods []string) ([]track, string) {
	var tracks []track
	var desc string
	pick := func(period, repID string, mk func(string, string, []span) track) {
		var spans []span
		rewindAt, rewind := uint64(1+rng.Intn(10)), rng.Intn(3) == 0
		for n := uint64(1); n <= 10; n++ {
			if rng.Intn(4) == 0 {
				continue
			}
			sp := span{first: n, last: n}
			if rewind && n >= rewindAt {
				sp.skew = -int64(30+rng.Intn(60)) * int64(mk(period, repID, nil).timescale)
			}
			spans = append(spans, sp)
		}
		if len(spans) == 0 {
			return
		}
		tracks = append(tracks, mk(period, repID, spans))
		desc += fmt.Sprintf("\n  %s/%s %v", period, repID, spans)
	}
	for i, period := range periods {
		first := len(tracks)
		pick(period, "v0", video)
		pick(period, "a0", audio)
		if rng.Intn(2) == 0 {
			pick(period, "t0", text)
		}
		if rng.Intn(3) == 0 {
			pick(period, "v1", video)
		}
		if rng.Intn(4) == 0 {
			pick(period, "v9", video) // the origin description does not name it
		}
		for j := first; j < len(tracks); j++ {
			tracks[j].base = int64(1000+i*100) * int64(tracks[j].timescale)
		}
	}
	return tracks, desc
}

// Over seeded random inputs (holes, rewinds, one or two periods, text, an
// unnamed Representation, every mode, the live window on and off) a served
// manifest lists something whenever the index has something to show, every
// listed segment is the one a client derives by position, and what is listed
// of a Representation is one run of consecutive numbers.
func TestServedManifestOfRandomHolesAndRewinds(t *testing.T) {
	const inputs = 2500
	rng := rand.New(rand.NewSource(20261209))
	started := time.Now()
	manifests := 0

	for it := 0; it < inputs; it++ {
		periods := []string{"p0"}
		origin := goldenOrigin("dynamic", goldenPeriod("p0", ` start="PT0S"`))
		if rng.Intn(2) == 0 {
			periods = append(periods, "p0.r1")
			origin = goldenOrigin("dynamic", goldenPeriod("p0", ` start="PT0S"`), goldenPeriod("p0.r1", ` start="PT20S"`))
		}
		tracks, desc := randomTracks(rng, periods)
		if len(tracks) == 0 {
			continue
		}
		snap := publish(t, index.PublishImmediately, tracks...)

		for _, m := range []Mode{ModeLive, ModeStaticIngesting, ModeStatic, ModeVOD} {
			for _, windowed := range []bool{false, true} {
				cfg := holeConfig(m)
				if windowed {
					cfg = goldenConfig(m)
				}
				failed := t.Failed()
				got := serve(t, origin, snap, cfg)
				manifests++
				fail := func(format string, args ...any) {
					t.Helper()
					t.Fatalf("input %d, mode %d, windowed %v: %s\nsegments:%s\n%s", it, m, windowed, fmt.Sprintf(format, args...), desc, got.raw)
				}
				if t.Failed() && !failed {
					fail("a client derives a different segment than the one stored")
				}

				// A named, timed audio or video Representation has something
				// to show: the manifest lists a segment of some period.
				shown := false
				for _, tr := range tracks {
					if tr.mediaType == index.MediaText || tr.repID == "v9" {
						continue
					}
					segs := snap.Published(tr.periodID, tr.asID, tr.repID)
					if m == ModeLive {
						segs = projectPublishedSegments(segs, cfg)
					}
					shown = shown || len(segs) > 0
				}
				listed := false
				for key, rep := range got.reps {
					listed = listed || len(rep.nos) > 0
					for i := 1; i < len(rep.nos); i++ {
						if rep.nos[i] != rep.nos[i-1]+1 {
							fail("%s lists %v, which is not consecutive", key, rep.nos)
						}
					}
				}
				if shown && !listed {
					fail("the manifest lists no segment of any period")
				}
				if shown && len(got.periods) == 0 {
					fail("the manifest has no Period")
				}
			}
		}
	}
	if manifests < inputs {
		t.Fatalf("only %d manifests were checked", manifests)
	}
	t.Logf("%d inputs, %d manifests in %s", inputs, manifests, time.Since(started).Round(time.Millisecond))
}
