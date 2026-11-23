package channel

// What a DASH channel in key mode decrypt shows of its decryption: the
// warnings that say what stays encrypted.

import (
	"fmt"
	"strings"

	"github.com/a840817a/sluice/internal/dashdecrypt"
	imdp "github.com/a840817a/sluice/internal/mpd"
)

// decryptWarnings is what status reports for a DASH decrypt channel: the
// registry's warnings, then hls_closed for each AdaptationSet of parsed,
// the MPD the channel serves from, that still carries ContentProtection
// while the channel is not served as HLS. It is nil for any other channel.
func (rt *Runtime) decryptWarnings(parsed *imdp.ParsedMPD, servesHLS bool) []dashdecrypt.Warning {
	if rt.decrypt == nil {
		return nil
	}
	out := rt.decrypt.Warnings()
	if servesHLS || parsed == nil {
		return out
	}
	for _, period := range parsed.Periods {
		for _, as := range period.AdaptationSets {
			if !as.Protected() {
				continue
			}
			var kids []string
			for _, cp := range as.ParsedContentProtections {
				if cp.DefaultKID != "" {
					kids = append(kids, strings.ToLower(strings.ReplaceAll(cp.DefaultKID, "-", "")))
					break
				}
			}
			out = append(out, dashdecrypt.Warning{
				Period: period.ID, AdaptationSet: as.ID, Kind: dashdecrypt.KindHLSClosed, KIDs: kids,
				Message: fmt.Sprintf("HLS is not served: %s AdaptationSet %s is still encrypted", as.MediaType, as.ID),
			})
		}
	}
	return out
}
