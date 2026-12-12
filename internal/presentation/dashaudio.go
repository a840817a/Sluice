package presentation

import (
	"strconv"
	"unicode"
	"unicode/utf8"

	imdp "github.com/a840817a/sluice/internal/mpd"
)

// The AudioChannelConfiguration schemes whose value gives a channel count.
const (
	schemeChannelCount = "urn:mpeg:dash:23003:3:audio_channel_configuration:2011"
	schemeCICP         = "urn:mpeg:mpegB:cicp:ChannelConfiguration"
	schemeDolbyTag     = "tag:dolby.com,2014:dash:audio_channel_configuration:2011"
	schemeDolbyURN     = "urn:dolby:dash:audio_channel_configuration:2011"
)

// cicpChannels maps an ISO/IEC 23091-3 ChannelConfiguration index to its
// channel count. Index 0 and those past the end are unknown.
var cicpChannels = [...]int{0, 1, 2, 3, 4, 5, 6, 8, 2, 3, 4, 7, 8, 24, 8, 12, 10, 12, 14, 12, 14}

// dolbyChannels is how many channels each bit of a Dolby channel mask
// denotes, from the most significant bit: L, C, R, Ls, Rs, Lc/Rc, Lrs/Rrs, Cs,
// Ts, Lsd/Rsd, Lw/Rw, Vhl/Vhr, Vhc, Lts/Rts, LFE2, LFE. A pair counts as two.
var dolbyChannels = [16]int{1, 1, 1, 1, 1, 2, 2, 1, 1, 2, 2, 2, 1, 2, 1, 1}

// audioChannelCount is the channel count the first configuration in lists
// gives, 0 when none does. A Representation's own configurations come before
// its AdaptationSet's, so callers pass them in that order. A configuration
// whose scheme this does not know, or whose value the scheme does not allow,
// is skipped.
func audioChannelCount(lists ...[]imdp.ChannelConfiguration) int {
	for _, list := range lists {
		for _, c := range list {
			if n := channelCountOf(c); n > 0 {
				return n
			}
		}
	}
	return 0
}

// channelCountOf is the channel count c states, 0 when it states none.
func channelCountOf(c imdp.ChannelConfiguration) int {
	switch c.SchemeIDURI {
	case schemeChannelCount:
		n, err := strconv.ParseUint(c.Value, 10, 8)
		if err != nil || n < 1 || n > 64 {
			return 0
		}
		return int(n)
	case schemeCICP:
		n, err := strconv.ParseUint(c.Value, 10, 8)
		if err != nil || int(n) >= len(cicpChannels) {
			return 0
		}
		return cicpChannels[n]
	case schemeDolbyTag, schemeDolbyURN:
		if len(c.Value) != 4 {
			return 0
		}
		mask, err := strconv.ParseUint(c.Value, 16, 16)
		if err != nil {
			return 0
		}
		n := 0
		for i, w := range dolbyChannels {
			if mask&(0x8000>>i) != 0 {
				n += w
			}
		}
		return n
	}
	return 0
}

// quotable reports whether s can be the text of an HLS quoted-string, which
// has no escape: it cannot when it is empty, is not valid UTF-8, or holds a
// double quote, a control character (C0 with TAB, CR and LF, DEL, C1) or a
// Unicode line or paragraph separator. Everything else, a backslash and
// white space and invisible characters included, is written as it is.
func quotable(s string) bool {
	if s == "" || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r == '"' || unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return false
		}
	}
	return true
}
