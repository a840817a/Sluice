package cenc

import (
	"bytes"
	"fmt"
	"slices"
)

// InitVerdict is whether an init segment can be decrypted with a set of
// keys, and what stands in the way when it cannot.
type InitVerdict struct {
	// Protection is the init's one encrypted track. It is nil for a clear
	// init, and when Err is set.
	Protection *TrackProtection
	// KIDs lists every KID the init names, across all its encrypted tracks.
	KIDs []KID
	// Missing lists, in byte order, the KIDs of Protection that have no key.
	Missing []KID
	// Err is why the init cannot be decrypted at all, whatever keys are
	// held: it cannot be read, or uses a scheme or track layout this
	// package does not decrypt (ErrUnsupportedScheme).
	Err error
}

// JudgeInit works out whether init can be decrypted with keys: it has at
// most one encrypted track, in a scheme this package decrypts, with a key
// held for each KID the track names (tenc's and those of its seig sample
// groups). A nil keys holds no key. A clear init has the zero verdict.
func JudgeInit(init []byte, keys KeyLookup) InitVerdict {
	tps, err := ReadInitProtection(init)
	if err != nil {
		return InitVerdict{Err: err}
	}
	var v InitVerdict
	for _, tp := range tps {
		for _, kid := range tp.KIDs() {
			if !slices.Contains(v.KIDs, kid) {
				v.KIDs = append(v.KIDs, kid)
			}
		}
	}
	switch len(tps) {
	case 0:
		return v
	case 1:
	default:
		v.Err = fmt.Errorf("%w: init has %d encrypted tracks", ErrUnsupportedScheme, len(tps))
		return v
	}
	v.Protection = &tps[0]
	for _, kid := range tps[0].KIDs() {
		if keys == nil {
			v.Missing = append(v.Missing, kid)
		} else if _, ok := keys(kid); !ok {
			v.Missing = append(v.Missing, kid)
		}
	}
	slices.SortFunc(v.Missing, func(a, b KID) int { return bytes.Compare(a[:], b[:]) })
	return v
}

// Decryptable reports whether the init can be decrypted with the keys it
// was judged against.
func (v InitVerdict) Decryptable() bool { return v.Err == nil && len(v.Missing) == 0 }
