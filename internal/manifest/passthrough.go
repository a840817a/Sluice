package manifest

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	gompeg "github.com/unki2aut/go-mpd"

	imdp "github.com/a840817a/sluice/internal/mpd"
)

// slotScheme starts the schemeIdUri of the placeholder elements passthrough
// writes; the rest of it names the slot.
const slotScheme = "urn:sluice:slot"

// passthrough carries source elements through go-mpd, which cannot write
// them: ContentProtection, whose prefixed attributes and children it drops,
// and Accessibility, which it does not model. The generator puts a
// placeholder where each element goes, and fill swaps every placeholder for
// the raw element it stands for.
//
// A placeholder is an element go-mpd can write at that position
// (ContentProtection, or Role for an Accessibility) whose schemeIdUri names
// its slot by number, after a nonce drawn per manifest. It is found by
// identity: never by matching attributes, which two elements may share, and
// never confused with text the source wrote.
type passthrough struct {
	cfg    GeneratorConfig
	prefix string // every slot's schemeIdUri, up to its number
	raws   []string
}

func newPassthrough(cfg GeneratorConfig) (*passthrough, error) {
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	return &passthrough{cfg: cfg, prefix: slotScheme + ":" + hex.EncodeToString(nonce[:]) + ":"}, nil
}

// slot reserves a slot for raw and returns the descriptor that holds its
// place. Call it only for an element that will be written: fill fails on a
// slot it does not find.
func (p *passthrough) slot(raw string) gompeg.Descriptor {
	scheme := p.prefix + strconv.Itoa(len(p.raws))
	p.raws = append(p.raws, raw)
	return gompeg.Descriptor{SchemeIDURI: &scheme}
}

// contentProtections returns a slot for each element of cps the config
// serves, holding the element with its PlayReady LA_URL already rewritten.
func (p *passthrough) contentProtections(cps []imdp.ParsedContentProtection) []gompeg.Descriptor {
	var out []gompeg.Descriptor
	rewriteLAURL := !p.cfg.DisablePlayReady && p.cfg.LicenseURL != ""
	for _, cp := range cps {
		if cp.SchemeIDURI == "" || !contentProtectionAllowed(cp.SchemeIDURI, p.cfg) {
			continue
		}
		raw := cp.RawXML
		if rewriteLAURL {
			raw = rewriteProElements(raw, p.cfg.LicenseURL)
		}
		out = append(out, p.slot(raw))
	}
	return out
}

// accessibility returns a slot, in the Role list's element type, for each
// Accessibility element of as.
func (p *passthrough) accessibility(as []imdp.Accessibility) []*gompeg.Descriptor {
	var out []*gompeg.Descriptor
	for _, a := range as {
		d := p.slot(accessibilityElement(a))
		out = append(out, &d)
	}
	return out
}

// fill replaces each slot in encoded with its element. Every slot handed out
// must appear exactly once; anything else is an error, not a manifest that
// hands a player another track's keys.
func (p *passthrough) fill(encoded []byte) ([]byte, error) {
	if len(p.raws) == 0 {
		return encoded, nil
	}
	s := string(encoded)
	var b strings.Builder
	used := make([]bool, len(p.raws))
	for {
		i, name := p.nextSlot(s)
		if i < 0 {
			break
		}
		open := `<` + name + ` schemeIdUri="` + p.prefix
		rest := s[i+len(open):]
		q := strings.IndexByte(rest, '"')
		if q < 0 {
			return nil, fmt.Errorf("manifest: unterminated %s slot", name)
		}
		n, err := strconv.Atoi(rest[:q])
		if err != nil || n < 0 || n >= len(p.raws) || used[n] {
			return nil, fmt.Errorf("manifest: unknown or repeated %s slot %q", name, rest[:q])
		}
		rest = rest[q+1:]
		var tail int
		switch {
		case strings.HasPrefix(rest, "/>"):
			tail = len("/>")
		case strings.HasPrefix(rest, "></"+name+">"):
			tail = len("></" + name + ">")
		default:
			return nil, fmt.Errorf("manifest: %s slot %d is not empty", name, n)
		}
		used[n] = true
		b.WriteString(s[:i])
		b.WriteString(p.raws[n])
		s = rest[tail:]
	}
	b.WriteString(s)
	for n, ok := range used {
		if !ok {
			return nil, errors.New("manifest: slot " + strconv.Itoa(n) + " was not written")
		}
	}
	return []byte(b.String()), nil
}

// nextSlot returns the offset of the first placeholder in s, of either
// element name, and that name; -1 if there is none.
func (p *passthrough) nextSlot(s string) (int, string) {
	best, bestName := -1, ""
	for _, name := range []string{"ContentProtection", "Role"} {
		if i := strings.Index(s, `<`+name+` schemeIdUri="`+p.prefix); i >= 0 && (best < 0 || i < best) {
			best, bestName = i, name
		}
	}
	return best, bestName
}
