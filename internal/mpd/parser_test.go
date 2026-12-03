package mpd

import (
	"os"
	"testing"
)

func TestParseManifest(t *testing.T) {
	data, err := os.ReadFile("../../testdata/manifest.mpd")
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	p, err := Parse(data)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	for _, period := range p.Periods {
		for _, as := range period.AdaptationSets {
			for _, rep := range as.Representations {
				tmpl := rep.effectiveTemplate(as)
				if tmpl == nil {
					t.Errorf("rep %q has no segment template", rep.ID)
					continue
				}
				lastSeg := tmpl.lastSegmentNumber(period.Duration)

				if lastSeg == 0 {
					t.Errorf("rep %q: lastSeg=0", rep.ID)
				}
				if tmpl.initURL(rep.ID) == "" {
					t.Errorf("rep %q: empty initURL", rep.ID)
				}
				if tmpl.segmentURL(1, 0, rep.ID) == "" || tmpl.segmentURL(lastSeg, 0, rep.ID) == "" {
					t.Errorf("rep %q: empty segment URL", rep.ID)
				}
			}
		}
	}

	if p.Type != PresentationStatic {
		t.Errorf("expected static, got %s", p.Type)
	}
	if len(p.Periods) != 1 {
		t.Errorf("expected 1 period, got %d", len(p.Periods))
	}
}
