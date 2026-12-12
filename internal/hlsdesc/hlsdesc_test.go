package hlsdesc

import (
	"strings"
	"testing"
)

func TestQuotableName(t *testing.T) {
	for name, tc := range map[string]struct {
		s    string
		want bool
	}{
		"plain":               {"English", true},
		"parentheses":         {"English (UK)", true},
		"full-width brackets": {"日本語（解説）", true},
		"padded":              {" padded ", true},
		"backslash":           {`back\slash`, true},
		"ideographic space":   {"日本語\u3000解説", true},
		"no-break space":      {"a\u00a0b", true},
		"zero-width space":    {"zero\u200bwidth", true},
		"zwj emoji sequence":  {"\U0001F468\u200d\U0001F469\u200d\U0001F467", true},
		"rtl mark":            {"a\u200fb", true},
		"ltr mark":            {"a\u200eb", true},
		"comma and equals":    {"x,CHANNELS=9", true},
		"8 KB":                {strings.Repeat("x", 8<<10), true},
		"quote":               {`say "hi"`, false},
		"LF":                  {"two\nlines", false},
		"CR":                  {"two\rlines", false},
		"TAB":                 {"tab\there", false},
		"BEL":                 {"bell\a", false},
		"NUL":                 {"nul\x00", false},
		"DEL":                 {"del\x7f", false},
		"NEL":                 {"c1\u0085", false},
		"line separator":      {"a\u2028b", false},
		"paragraph separator": {"a\u2029b", false},
		"invalid UTF-8":       {"bad\xffutf8", false},
		"empty":               {"", false},
	} {
		if got := QuotableName(tc.s); got != tc.want {
			t.Errorf("%s: QuotableName(%q) = %v, want %v", name, tc.s, got, tc.want)
		}
	}
}
