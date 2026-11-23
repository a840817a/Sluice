package dashdecrypt

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/a840817a/sluice/internal/cenc"
	imdp "github.com/a840817a/sluice/internal/mpd"
)

// Warning kinds.
const (
	// KindMissingKey: an AdaptationSet stays encrypted because the channel
	// holds no key for one of its KIDs, which the warning lists; or, in a
	// decrypted AdaptationSet, a representation is refused or segments whose
	// samples rotate to one of those KIDs are withheld until its key is added.
	KindMissingKey = "missing_key"
	// KindUnsupportedScheme: an AdaptationSet stays encrypted because a
	// representation uses a scheme or feature internal/cenc does not decrypt
	// (cens, cbc1, a malformed seig sample group, several encrypted tracks in
	// one init).
	KindUnsupportedScheme = "unsupported_scheme"
	// KindMalformed: an init or segment could not be read, so the
	// AdaptationSet stays encrypted or a segment was dropped.
	KindMalformed = "malformed"
	// KindKeyUnmatched: a key whose KID no init or decrypted segment of the
	// channel has used so far. A key used only by the seig sample groups of
	// later segments is listed until one of them decrypts with it. Reported
	// only once the channel has read an init.
	KindKeyUnmatched = "key_unmatched"
	// KindConversionFailed: converting an AdaptationSet stored as ciphertext
	// to clear, once keys were added, failed or was refused, so it stays
	// encrypted until keys are added again.
	KindConversionFailed = "conversion_failed"
	// KindHLSClosed: the channel is not served as HLS because an
	// AdaptationSet still carries ContentProtection.
	KindHLSClosed = "hls_closed"
)

// Warning says why part of a DASH decrypt channel is not decrypted, or not
// served as HLS. Period and AdaptationSet are empty for a channel-level
// warning. KIDs are hex; a warning never holds a key.
type Warning struct {
	Period        string   `json:"period"`
	AdaptationSet string   `json:"adaptation_set,omitempty"`
	Kind          string   `json:"kind"`
	KIDs          []string `json:"kids,omitempty"`
	Message       string   `json:"message"`
}

// Warnings returns the registry's warnings, AdaptationSet ones in period and
// AdaptationSet order, then key_unmatched, then, when the channel is not
// served as HLS (servesHLS false), hls_closed for each AdaptationSet of
// served, the MPD the channel serves (Serve), that still carries
// ContentProtection, in MPD order. A missing_key warning lists the KIDs
// that have no key held now: for a decrypted AdaptationSet, those its
// refused representations and withheld segments need; for one stored as
// ciphertext, those its inits need and its latest conversion lacked.
func (r *Registry) Warnings(served *imdp.ParsedMPD, servesHLS bool) []Warning {
	out := r.stateWarnings()
	if servesHLS || served == nil {
		return out
	}
	for _, period := range served.Periods {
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
			out = append(out, Warning{
				Period: period.ID, AdaptationSet: as.ID, Kind: KindHLSClosed, KIDs: kids,
				Message: fmt.Sprintf("HLS is not served: %s AdaptationSet %s is still encrypted", as.MediaType, as.ID),
			})
		}
	}
	return out
}

// stateWarnings is Warnings without hls_closed: what the registry's own
// state says.
func (r *Registry) stateWarnings() []Warning {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Warning, 0, len(r.notes)+1)
	for _, w := range r.notes {
		w.KIDs = slices.Clone(w.KIDs)
		out = append(out, w)
	}
	for as, st := range r.decrypted {
		if w, ok := r.missingOf(as, st); ok {
			out = append(out, w)
		}
	}
	ciphertext := func(as ASKey) {
		var kids []cenc.KID
		for _, k := range slices.Concat(r.kept[as], r.lacked[as]) {
			if _, held := r.keys[k]; !held && !slices.Contains(kids, k) {
				kids = append(kids, k)
			}
		}
		if len(kids) > 0 {
			w := missingKeyWarning(kids, nil, nil)
			w.Period, w.AdaptationSet = as.PeriodID, as.ASID
			out = append(out, w)
		}
	}
	for as := range r.kept {
		ciphertext(as)
	}
	for as := range r.lacked {
		if _, ok := r.kept[as]; !ok {
			ciphertext(as)
		}
	}
	slices.SortFunc(out, func(a, b Warning) int {
		return strings.Compare(a.Period+"\x00"+a.AdaptationSet+"\x00"+a.Kind, b.Period+"\x00"+b.AdaptationSet+"\x00"+b.Kind)
	})
	if len(r.seen) > 0 {
		var unmatched []string
		for kid := range r.keys {
			if !r.seen[kid] {
				unmatched = append(unmatched, kid.String())
			}
		}
		if len(unmatched) > 0 {
			slices.Sort(unmatched)
			out = append(out, Warning{Kind: KindKeyUnmatched, KIDs: unmatched,
				Message: "no init or segment seen so far uses these keys"})
		}
	}
	return out
}

// repInit is one representation's init segment, as the origin serves it.
type repInit struct {
	repID string
	data  []byte
}

// decision is what decide makes of an AdaptationSet's inits.
type decision struct {
	// reps holds each encrypted representation's protection. It is empty for
	// a clear AdaptationSet.
	reps map[string]cenc.TrackProtection
	// warning, when set, says why the AdaptationSet cannot be decrypted.
	warning *Warning
	// missing lists the KIDs of a missing_key warning.
	missing []cenc.KID
	// kids lists every KID the inits carry.
	kids []cenc.KID
}

// decide works out whether an AdaptationSet whose representations have
// inits can be decrypted with keys: every encrypted representation has one
// encrypted track, in a scheme internal/cenc decrypts, with a key held for
// each KID its init names (tenc's and those of its seig sample groups).
func decide(inits []repInit, keys cenc.KeySet) decision {
	d := decision{reps: make(map[string]cenc.TrackProtection)}
	var missing []cenc.KID
	var fail *Warning
	for _, in := range inits {
		v := cenc.JudgeInit(in.data, keys.Lookup)
		for _, kid := range v.KIDs {
			if !slices.Contains(d.kids, kid) {
				d.kids = append(d.kids, kid)
			}
		}
		if v.Err != nil {
			if fail == nil {
				kind := KindMalformed
				if errors.Is(v.Err, cenc.ErrUnsupportedScheme) {
					kind = KindUnsupportedScheme
				}
				fail = &Warning{Kind: kind, Message: fmt.Sprintf("representation %s: %v", in.repID, v.Err)}
			}
			continue
		}
		if v.Protection == nil {
			continue
		}
		d.reps[in.repID] = *v.Protection
		for _, kid := range v.Missing {
			if !slices.Contains(missing, kid) {
				missing = append(missing, kid)
			}
		}
	}
	switch {
	case fail != nil:
		d.warning = fail
	case len(missing) > 0:
		slices.SortFunc(missing, func(a, b cenc.KID) int { return bytes.Compare(a[:], b[:]) })
		d.missing = missing
		w := missingKeyWarning(missing, nil, nil)
		d.warning = &w
	}
	if d.warning != nil {
		d.reps = nil
	}
	return d
}

// missingKeyWarning is the missing_key warning for kids, which have no key
// held, whatever lacks them: an AdaptationSet stored as ciphertext, or a
// decrypted one whose representations refused names, and whose segments
// from representations withheld names, need them.
func missingKeyWarning(kids []cenc.KID, refused, withheld []string) Warning {
	kids = slices.Clone(kids)
	slices.SortFunc(kids, func(a, b cenc.KID) int { return bytes.Compare(a[:], b[:]) })
	msg := "no content key held for these KIDs"
	if len(refused) > 0 {
		msg += "; representations refused: " + strings.Join(slices.Sorted(slices.Values(refused)), ", ")
	}
	if len(withheld) > 0 {
		msg += "; segments that use them withheld from representations: " + strings.Join(slices.Sorted(slices.Values(withheld)), ", ")
	}
	return Warning{Kind: KindMissingKey, KIDs: kidStrings(kids), Message: msg}
}

// kidStrings returns kids in hex, as a Warning lists them.
func kidStrings(kids []cenc.KID) []string {
	out := make([]string, len(kids))
	for i, k := range kids {
		out[i] = k.String()
	}
	return out
}
