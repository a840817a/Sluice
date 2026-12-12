package hlsout

import (
	"fmt"
	"strings"
	"testing"

	"github.com/a840817a/sluice/internal/hlsdesc"
)

// A NAME the one usability rule accepts is written as it is; any other is
// written with %q, as it always was, so it cannot leave its line or its quotes.
func TestMasterAudioNameLine(t *testing.T) {
	for name, tc := range map[string]struct {
		in   string
		want string // the NAME attribute; "" means fmt's %q of in
	}{
		"plain":             {"English", `NAME="English"`},
		"backslash":         {`back\slash`, `NAME="back\slash"`},
		"ideographic space": {"日本語\u3000解説", "NAME=\"日本語\u3000解説\""},
		"zero-width space":  {"a\u200bb", "NAME=\"a\u200bb\""},
		"comma and equals":  {"x,CHANNELS=9", `NAME="x,CHANNELS=9"`},
		"quote":             {`say "hi"`, ""},
		"LF":                {"a\n#EXT-X-ENDLIST", ""},
		"CR":                {"a\rb", ""},
		"TAB":               {"a\tb", ""},
		"line separator":    {"a\u2028b", ""},
		"empty":             {"", ""},
		"invalid UTF-8":     {"bad\xffutf8", ""},
	} {
		want := tc.want
		if want == "" {
			want = fmt.Sprintf("NAME=%q", tc.in)
		}
		got := string(Master(nil, MasterOptions{GatewayBaseURL: "http://gw", ChannelID: "ch",
			Renditions: []hlsdesc.Rendition{{RepID: "a0", GroupID: "g", Name: tc.in}}}))
		line := `#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="g",` + want + `,URI="http://gw/v1/channels/ch/media/a0.m3u8"` + "\n"
		if !strings.Contains(got, line) {
			t.Errorf("%s: master lacks %q:\n%s", name, line, got)
		}
		if n := strings.Count(got, "\n"); n != 3 {
			t.Errorf("%s: master has %d lines, want 3:\n%s", name, n, got)
		}
	}
}
