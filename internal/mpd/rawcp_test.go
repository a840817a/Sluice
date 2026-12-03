package mpd

import (
	"os"
	"strings"
	"testing"
)

// The repo's manifest.mpd is a real PlayReady and Widevine protected MPD. Each
// of its two AdaptationSets carries three ContentProtection elements, which
// come back as their source bytes, in document order and with their
// children, while its Representations carry none.
func TestExtractRawContentProtections(t *testing.T) {
	data, err := os.ReadFile("../../testdata/manifest.mpd")
	if err != nil {
		t.Fatal(err)
	}
	const widevinePSSH = `<cenc:pssh>AAAANHBzc2gAAAAA7e+LqXnWSs6jyCfc1R0h7QAAABQIARIQ5JercGICQBaeIsUV22WRWw==</cenc:pssh>`
	sets := extractRawContentProtections(data)
	if len(sets) != 2 {
		t.Fatalf("got %d AdaptationSets, want 2", len(sets))
	}
	for i, as := range sets {
		if len(as.AS) != 3 {
			t.Fatalf("AdaptationSet %d: %d ContentProtections, want 3", i, len(as.AS))
		}
		for _, cp := range as.AS {
			if !strings.HasPrefix(cp, "<ContentProtection ") || !strings.HasSuffix(cp, ">") {
				t.Errorf("AdaptationSet %d: %q is not one whole element", i, cp)
			}
		}
		mp4, playReady, widevine := as.AS[0], as.AS[1], as.AS[2]
		if !strings.Contains(mp4, `schemeIdUri="urn:mpeg:dash:mp4protection:2011"`) || !strings.Contains(mp4, `value="cenc"`) ||
			strings.Contains(mp4, "pssh") {
			t.Errorf("AdaptationSet %d: first element = %q, want the bare mp4protection one", i, mp4)
		}
		if !strings.Contains(playReady, "urn:uuid:9a04f079-9840-4286-ab92-e65be0885f95") ||
			!strings.Contains(playReady, "<mspr:pro>") || !strings.Contains(playReady, "</mspr:pro>") ||
			!strings.Contains(playReady, "<cenc:pssh>") {
			t.Errorf("AdaptationSet %d: second element lacks the PlayReady header and pssh:\n%s", i, playReady)
		}
		if !strings.Contains(widevine, "urn:uuid:edef8ba9-79d6-4ace-a3c8-27dcd51d21ed") || !strings.Contains(widevine, widevinePSSH) {
			t.Errorf("AdaptationSet %d: third element lacks the Widevine pssh:\n%s", i, widevine)
		}
		for j, cps := range as.Reps {
			if len(cps) != 0 {
				t.Errorf("AdaptationSet %d Representation %d: %d ContentProtections, want none", i, j, len(cps))
			}
		}
	}
}
