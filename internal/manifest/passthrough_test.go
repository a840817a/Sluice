package manifest

import (
	"strings"
	"testing"

	imdp "github.com/a840817a/sluice/internal/mpd"
)

// Every source element go-mpd cannot write comes back exactly once, in the
// place its own slot held, whatever the slots' order in the document, and
// text in the source that looks like a slot is not mistaken for one.
func TestPassthroughFillsEverySlotByIdentity(t *testing.T) {
	const (
		cpAS0  = `<ContentProtection schemeIdUri="urn:x" value="cenc"><foo>CP-AS0</foo></ContentProtection>`
		cpRep0 = `<ContentProtection schemeIdUri="urn:x" value="cenc"><foo>CP-REP0</foo></ContentProtection>`
		acc0   = `<Accessibility schemeIdUri="urn:acc:0" value="ACC-AS0"/>`
	)
	tests := []struct {
		name                 string
		as0, rep0, as1, rep1 string
		// want maps a marker to the number of times it must appear.
		want map[string]int
		// placement is the expected cpPlacement of the served manifest.
		placement map[string][]string
		// before names two markers: the first must precede the second.
		before [][2]string
	}{
		{
			name: "ContentProtection only",
			as0:  cpAS0,
			want: map[string]int{"CP-AS0": 1},
			placement: map[string][]string{
				"as0": {"CP-AS0"},
			},
		},
		{
			name:   "Accessibility only",
			as0:    acc0,
			want:   map[string]int{`value="ACC-AS0"`: 1},
			before: [][2]string{{`value="ACC-AS0"`, `<Representation id="v0"`}},
		},
		{
			name: "both on one AdaptationSet",
			as0:  cpAS0 + acc0,
			as1:  `<ContentProtection schemeIdUri="urn:x" value="cenc"><foo>CP-AS1</foo></ContentProtection>`,
			want: map[string]int{"CP-AS0": 1, `value="ACC-AS0"`: 1, "CP-AS1": 1},
			placement: map[string][]string{
				"as0": {"CP-AS0"},
				"as1": {"CP-AS1"},
			},
			before: [][2]string{{`value="ACC-AS0"`, `<Representation id="v0"`}, {"CP-AS0", `<Representation id="v0"`},
				// go-mpd writes the Role list, where Accessibility sits, ahead of
				// ContentProtection; slots swapped by order would reverse them.
				{`value="ACC-AS0"`, "CP-AS0"}},
		},
		{
			name: "Representation-level ContentProtection",
			rep0: cpRep0,
			as1:  `<ContentProtection schemeIdUri="urn:x" value="cenc"><foo>CP-AS1</foo></ContentProtection>`,
			want: map[string]int{"CP-REP0": 1, "CP-AS1": 1},
			placement: map[string][]string{
				"as0/v0": {"CP-REP0"},
				"as1":    {"CP-AS1"},
			},
		},
		{
			name: "source text that looks like a slot",
			as0: `<ContentProtection schemeIdUri="urn:x" value="cenc"><foo>urn:sluice:slot:0000000000000000:1</foo></ContentProtection>` +
				`<Accessibility schemeIdUri="urn:acc:0" value="urn:sluice:slot:0000000000000000:0"/>`,
			want: map[string]int{
				"<foo>urn:sluice:slot:0000000000000000:1</foo>": 1,
				`value="urn:sluice:slot:0000000000000000:0"`:    1,
			},
			placement: map[string][]string{
				"as0": {"urn:sluice:slot:0000000000000000:1"},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, err := imdp.Parse([]byte(twoASSourceMPD(tc.as0, tc.rep0, tc.as1, tc.rep1)))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			served, err := Generate(p, twoASIndex(t), cpTestConfig)
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}
			out := string(served)
			// The source text above legitimately holds the slot scheme, so a
			// leaked placeholder is told by its element, not by the scheme.
			if strings.Contains(out, `schemeIdUri="`+slotScheme) {
				t.Errorf("served manifest leaks a slot:\n%s", out)
			}
			for marker, n := range tc.want {
				if got := strings.Count(out, marker); got != n {
					t.Errorf("%q appears %d times, want %d:\n%s", marker, got, n, out)
				}
			}
			if tc.placement != nil {
				got := cpPlacement(t, []byte(out))
				if len(got) != len(tc.placement) {
					t.Errorf("ContentProtection placement = %v, want %v", got, tc.placement)
				}
				for where, markers := range tc.placement {
					if strings.Join(got[where], ",") != strings.Join(markers, ",") {
						t.Errorf("ContentProtection at %s = %v, want %v", where, got[where], markers)
					}
				}
			}
			for _, pair := range tc.before {
				a, b := strings.Index(out, pair[0]), strings.Index(out, pair[1])
				if a < 0 || b < 0 || a > b {
					t.Errorf("%q must precede %q (at %d, %d):\n%s", pair[0], pair[1], a, b, out)
				}
			}
		})
	}
}
