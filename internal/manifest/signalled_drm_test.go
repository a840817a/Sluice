package manifest

import (
	"testing"

	imdp "github.com/a840817a/sluice/internal/mpd"
)

const (
	schemeCENC      = "urn:mpeg:dash:mp4protection:2011"
	schemePlayReady = "urn:uuid:9a04f079-9840-4286-ab92-e65be0885f95"
	schemeWidevine  = "urn:uuid:edef8ba9-79d6-4ace-a3c8-27dcd51d21ed"
	schemeClearKey  = "urn:uuid:e2719d58-a985-b3c9-781a-b030af78d30e"
)

func cps(schemes ...string) []imdp.ParsedContentProtection {
	var out []imdp.ParsedContentProtection
	for _, s := range schemes {
		out = append(out, imdp.ParsedContentProtection{SchemeIDURI: s, System: imdp.ClassifyScheme(s)})
	}
	return out
}

// period is one period of one AdaptationSet, with asCPs on the
// AdaptationSet and repCPs on its one Representation.
func period(id string, asCPs, repCPs []imdp.ParsedContentProtection) *imdp.ParsedPeriod {
	return &imdp.ParsedPeriod{ID: id, AdaptationSets: []*imdp.ParsedAdaptationSet{{
		ID: "0", ParsedContentProtections: asCPs,
		Representations: []*imdp.ParsedRepresentation{{ID: "v", ParsedContentProtections: repCPs}},
	}}}
}

func mpdOf(periods ...*imdp.ParsedPeriod) *imdp.ParsedMPD { return &imdp.ParsedMPD{Periods: periods} }

// SignalledDRM reports a system when the manifest Generate writes from the
// same description and switches carries its ContentProtection: its own
// element, or the common mp4protection element, which both systems key on.
func TestSignalledDRM(t *testing.T) {
	type want struct{ pr, wv bool }
	switches := []struct {
		name   string
		pr, wv bool
	}{{"both", true, true}, {"playready", true, false}, {"widevine", false, true}, {"neither", false, false}}
	cases := []struct {
		name string
		p    *imdp.ParsedMPD
		// carried is what the description signals with both switches on.
		carried want
	}{
		{"no description", nil, want{}},
		{"clear", mpdOf(period("0", nil, nil)), want{}},
		{"cenc and both systems", mpdOf(period("0", cps(schemeCENC, schemePlayReady, schemeWidevine), nil)), want{true, true}},
		{"cenc and Widevine", mpdOf(period("0", cps(schemeCENC, schemeWidevine), nil)), want{true, true}},
		{"Widevine alone", mpdOf(period("0", cps(schemeWidevine), nil)), want{false, true}},
		{"PlayReady alone", mpdOf(period("0", cps(schemePlayReady), nil)), want{true, false}},
		{"on the Representation", mpdOf(period("0", nil, cps(schemePlayReady))), want{true, false}},
		{"another system only", mpdOf(period("0", cps(schemeClearKey), nil)), want{}},
		{"no schemeIdUri", mpdOf(period("0", []imdp.ParsedContentProtection{{System: imdp.ContentProtectionWidevine}}, nil)), want{}},
		{"clear period first, then protected", mpdOf(period("0", nil, nil), period("1", cps(schemeWidevine), nil)), want{false, true}},
		{"protected period first, then clear", mpdOf(period("0", cps(schemePlayReady), nil), period("1", nil, nil)), want{true, false}},
	}
	for _, c := range cases {
		for _, s := range switches {
			t.Run(c.name+"/"+s.name, func(t *testing.T) {
				pr, wv := SignalledDRM(c.p, GeneratorConfig{DisablePlayReady: !s.pr, DisableWidevine: !s.wv})
				// The common element is dropped only when both switches are off,
				// so with one switch on it still signals that one system.
				exp := want{c.carried.pr && s.pr, c.carried.wv && s.wv}
				if (want{pr, wv}) != exp {
					t.Errorf("SignalledDRM = playready %v widevine %v, want %v %v", pr, wv, exp.pr, exp.wv)
				}
			})
		}
	}
}
