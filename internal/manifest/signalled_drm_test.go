package manifest

import (
	"regexp"
	"strings"
	"testing"

	"github.com/a840817a/sluice/internal/index"
	imdp "github.com/a840817a/sluice/internal/mpd"
)

const (
	cpCENC      = `<ContentProtection schemeIdUri="urn:mpeg:dash:mp4protection:2011" value="cenc"/>`
	cpPlayReady = `<ContentProtection schemeIdUri="urn:uuid:9a04f079-9840-4286-ab92-e65be0885f95" value="MSPR 2.0"/>`
	cpWidevine  = `<ContentProtection schemeIdUri="urn:uuid:edef8ba9-79d6-4ace-a3c8-27dcd51d21ed" value="Widevine"/>`
	cpClearKey  = `<ContentProtection schemeIdUri="urn:uuid:e2719d58-a985-b3c9-781a-b030af78d30e" value="ClearKey1.0"/>`
	cpNoScheme  = `<ContentProtection value="cenc"/>`
)

type drmPair struct{ pr, wv bool }

// protect puts cps at the top of goldenPeriod's video AdaptationSet, or of
// its v0 Representation when onRep is set.
func protect(period, cps string, onRep bool) string {
	open := `<AdaptationSet id="1" mimeType="video/mp4" contentType="video">`
	if onRep {
		open = `<Representation id="v0" bandwidth="800000" codecs="avc1.64001f" width="640" height="360">`
	}
	return strings.Replace(period, open, open+cps, 1)
}

var servedScheme = regexp.MustCompile(`<ContentProtection[^>]*\sschemeIdUri="([^"]*)"`)

// signalledBy is what the manifest Generate wrote signals under switches
// on: a system's own ContentProtection, or the common one for both.
func signalledBy(out []byte, on drmPair) drmPair {
	var got drmPair
	for _, m := range servedScheme.FindAllSubmatch(out, -1) {
		switch imdp.ClassifyScheme(string(m[1])) {
		case imdp.ContentProtectionPlayReady:
			got.pr = true
		case imdp.ContentProtectionWidevine:
			got.wv = true
		case imdp.ContentProtectionCENC:
			got = drmPair{true, true}
		}
	}
	return drmPair{got.pr && on.pr, got.wv && on.wv}
}

var drmSwitchCases = []struct {
	name string
	on   drmPair
}{{"both", drmPair{true, true}}, {"playready", drmPair{true, false}}, {"widevine", drmPair{false, true}}, {"neither", drmPair{}}}

// SignalledDRM reports a system exactly when the manifest Generate writes
// from the same description, snapshot and config carries its
// ContentProtection, or the common mp4protection one, which both systems key
// on: in every row, it equals what the generated manifest signals. carried,
// when set, is what the row signals with both switches on.
func TestSignalledDRMIsWhatTheManifestSignals(t *testing.T) {
	two := func(cp0, cp1 string) string {
		return goldenOrigin("dynamic", protect(goldenPeriod("p0", ` start="PT0S"`), cp0, false),
			protect(goldenPeriod("p1", ` start="PT40S"`), cp1, false))
	}
	one := func(cps string, onRep bool) string {
		return goldenOrigin("dynamic", protect(goldenPeriod("p0", ` start="PT0S"`), cps, onRep))
	}
	// cps on goldenPeriod's v1 alone, a Representation nothing is published
	// for: the manifest lists it from its template unless the period is cut.
	onV1 := func(cps string) string {
		v1 := `<Representation id="v1" bandwidth="400000" codecs="avc1.64001f" width="320" height="180">`
		return goldenOrigin("dynamic", strings.Replace(goldenPeriod("p0", ` start="PT0S"`), v1, v1+cps, 1))
	}
	tracks := func(v0, v1 []span) []track {
		out := at(1000, video("p0", "v0", v0), audio("p0", "a0", nos(1, 9)))
		if v1 != nil {
			out = append(out, at(1000, video("p1", "v0", v1), audio("p1", "a0", nos(1, 9)))...)
		}
		return out
	}
	whole, holed := nos(1, 9), nos(1, 3, 7, 9)
	cases := []struct {
		name   string
		origin string
		tracks []track
		live   *drmPair // nil: only the manifest decides
		vod    *drmPair
	}{
		{"clear", one("", false), tracks(whole, nil), &drmPair{}, &drmPair{}},
		{"cenc and both systems", one(cpCENC+cpPlayReady+cpWidevine, false), tracks(whole, nil), &drmPair{true, true}, &drmPair{true, true}},
		{"cenc and Widevine", one(cpCENC+cpWidevine, false), tracks(whole, nil), &drmPair{true, true}, &drmPair{true, true}},
		{"Widevine alone", one(cpWidevine, false), tracks(whole, nil), &drmPair{false, true}, &drmPair{false, true}},
		{"PlayReady alone", one(cpPlayReady, false), tracks(whole, nil), &drmPair{true, false}, &drmPair{true, false}},
		{"on the Representation", one(cpPlayReady, true), tracks(whole, nil), &drmPair{true, false}, &drmPair{true, false}},
		{"another system only", one(cpClearKey, false), tracks(whole, nil), &drmPair{}, &drmPair{}},
		{"no schemeIdUri", one(cpNoScheme, false), tracks(whole, nil), &drmPair{}, &drmPair{}},
		{"clear period first, then protected", two("", cpWidevine), tracks(whole, whole), &drmPair{false, true}, &drmPair{false, true}},
		{"protected period first, then clear", two(cpPlayReady, ""), tracks(whole, whole), &drmPair{true, false}, &drmPair{true, false}},
		// A hole in timed video cuts the presentation: live keeps the newest
		// run, so drops the periods before the holed one; a VOD keeps the
		// oldest, so drops those after it. A dropped period signals nothing.
		{"protected p0, hole in p1", two(cpWidevine, ""), tracks(whole, holed), &drmPair{}, &drmPair{false, true}},
		{"protected p1, hole in p1", two("", cpWidevine), tracks(whole, holed), &drmPair{false, true}, &drmPair{false, true}},
		{"protected p0, hole in p0", two(cpWidevine, ""), tracks(holed, whole), &drmPair{false, true}, &drmPair{false, true}},
		{"protected p1, hole in p0", two("", cpWidevine), tracks(holed, whole), &drmPair{false, true}, &drmPair{}},
		{"protected p1 with nothing published", two("", cpWidevine), tracks(whole, nil), nil, nil},
		// A Representation the manifest leaves out signals nothing, though a
		// clear sibling in its AdaptationSet is listed.
		{"protected unpublished v1 in a cut period", onV1(cpWidevine), tracks(holed, nil), &drmPair{}, &drmPair{}},
		{"protected unpublished v1 in an uncut period", onV1(cpWidevine), tracks(whole, nil), &drmPair{false, true}, &drmPair{false, true}},
	}
	for _, c := range cases {
		p, err := imdp.Parse([]byte(c.origin))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		snap := publish(t, index.PublishImmediately, c.tracks...)
		for _, mode := range []struct {
			name    string
			mode    Mode
			carried *drmPair
		}{{"live", ModeLive, c.live}, {"vod", ModeVOD, c.vod}} {
			for _, sw := range drmSwitchCases {
				t.Run(c.name+"/"+mode.name+"/"+sw.name, func(t *testing.T) {
					cfg := holeConfig(mode.mode)
					cfg.DisablePlayReady, cfg.DisableWidevine = !sw.on.pr, !sw.on.wv
					out, err := Generate(p, snap, cfg)
					if err != nil {
						t.Fatal(err)
					}
					pr, wv := SignalledDRM(p, snap, cfg)
					got := drmPair{pr, wv}
					if served := signalledBy(out, sw.on); got != served {
						t.Errorf("SignalledDRM = %+v, but the manifest signals %+v:\n%s", got, served, out)
					}
					if mode.carried != nil {
						if want := (drmPair{mode.carried.pr && sw.on.pr, mode.carried.wv && sw.on.wv}); got != want {
							t.Errorf("SignalledDRM = %+v, want %+v", got, want)
						}
					}
				})
			}
		}
	}
}

// Without a description there is no manifest, and nothing is signalled.
func TestSignalledDRMWithoutADescription(t *testing.T) {
	if pr, wv := SignalledDRM(nil, index.Snapshot{}, holeConfig(ModeLive)); pr || wv {
		t.Errorf("SignalledDRM(nil) = %v %v, want neither", pr, wv)
	}
}
