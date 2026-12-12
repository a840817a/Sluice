package presentation

import "strconv"

// quotable reports whether s can be written as an HLS quoted-string, which
// has no escape: the %q the playlist writer uses must leave it as it is.
func quotable(s string) bool {
	return strconv.Quote(s) == `"`+s+`"`
}
