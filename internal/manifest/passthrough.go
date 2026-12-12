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
// and Accessibility, Label and AudioChannelConfiguration, which it does not
// model. The generator puts a placeholder where each element goes, and fill
// swaps every placeholder for the raw element it stands for.
//
// A placeholder is an element go-mpd can write at that position whose
// schemeIdUri names its slot by number, after a nonce drawn per manifest. A
// ContentProtection's placeholder is a ContentProtection, at either level.
// The others depend on the level: in an AdaptationSet a Role stands for an
// AudioChannelConfiguration, a Label or an Accessibility, and in a
// Representation a ContentProtection stands for an AudioChannelConfiguration.
// A placeholder is found by identity: never by matching attributes, which two
// elements may share, and never confused with text the source wrote.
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

// sourceDescriptors are the source descriptors of one AdaptationSet or
// Representation, each as the raw element it is written as. descriptorsOf
// fills the ContentProtection, Accessibility and Role elements; a writer that
// states AudioChannelConfiguration and Label elements itself sets them after.
type sourceDescriptors struct {
	ChannelConfigurations []string
	Labels                []string
	ContentProtections    []string
	Accessibility         []string
	Roles                 []string
}

// descriptorsOf spells the descriptors of an AdaptationSet (or, with no
// accessibility and roles, of a Representation) as raw elements. It is the
// one place that decides which source descriptors a manifest carries: a
// ContentProtection without a scheme, or one cfg's DRM switches turn off, is
// dropped. rewriteLAURL says whether the PlayReady LA_URL is rewritten to
// cfg.LicenseURL; the served manifest does, local.mpd never.
func descriptorsOf(cps []imdp.ParsedContentProtection, accessibility []imdp.Accessibility, roles []*gompeg.Descriptor, cfg GeneratorConfig, rewriteLAURL bool) sourceDescriptors {
	var d sourceDescriptors
	for _, cp := range cps {
		if !servesContentProtection(cp, cfg) {
			continue
		}
		raw := cp.RawXML
		if rewriteLAURL && !cfg.DisablePlayReady && cfg.LicenseURL != "" {
			raw = rewriteProElements(raw, cfg.LicenseURL)
		}
		d.ContentProtections = append(d.ContentProtections, raw)
	}
	for _, a := range accessibility {
		d.Accessibility = append(d.Accessibility, accessibilityElement(a))
	}
	for _, r := range roles {
		if r == nil {
			continue
		}
		var scheme, value string
		if r.SchemeIDURI != nil {
			scheme = *r.SchemeIDURI
		}
		if r.Value != nil {
			value = *r.Value
		}
		d.Roles = append(d.Roles, descriptorElement("Role", "", scheme, value))
	}
	return d
}

// InSchemaOrder returns the elements in the order the DASH schema puts them:
// AudioChannelConfiguration, then Label (as the served manifest orders them),
// then ContentProtection, Accessibility and Role.
func (d sourceDescriptors) InSchemaOrder() []string {
	var out []string
	out = append(out, d.ChannelConfigurations...)
	out = append(out, d.Labels...)
	out = append(out, d.ContentProtections...)
	out = append(out, d.Accessibility...)
	return append(out, d.Roles...)
}

// slots returns a placeholder descriptor for each of raws.
func (p *passthrough) slots(raws []string) []gompeg.Descriptor {
	var out []gompeg.Descriptor
	for _, raw := range raws {
		out = append(out, p.slot(raw))
	}
	return out
}

// contentProtections returns a slot for each ContentProtection the config
// serves, holding the element with its PlayReady LA_URL already rewritten.
func (p *passthrough) contentProtections(cps []imdp.ParsedContentProtection) []gompeg.Descriptor {
	return p.slots(descriptorsOf(cps, nil, nil, p.cfg, true).ContentProtections)
}

// accessibility returns a slot, in the Role list's element type, for each
// Accessibility element of as.
func (p *passthrough) accessibility(as []imdp.Accessibility) []*gompeg.Descriptor {
	return p.roleSlots(descriptorsOf(nil, as, nil, p.cfg, true).Accessibility)
}

// setPreamble returns the slots that stand ahead of an AdaptationSet's
// Accessibility and Role elements, in the Role list's element type: its
// AudioChannelConfiguration elements (only when channelConfigurations says the
// period writes them), then its Labels, the order the schema gives
// RepresentationBase. go-mpd writes the Role list first among a set's
// children, so these are the places before the Accessibility slots.
func (p *passthrough) setPreamble(as *imdp.ParsedAdaptationSet, channelConfigurations bool) []*gompeg.Descriptor {
	var raws []string
	if channelConfigurations {
		raws = channelConfigurationElements(as.ChannelConfigurations)
	}
	raws = append(raws, labelElements(as.Labels)...)
	return p.roleSlots(raws)
}

// channelConfigurations returns a slot, in a Representation's
// ContentProtection list, for each AudioChannelConfiguration of it. They go
// ahead of the ContentProtection slots, as the schema orders them.
func (p *passthrough) channelConfigurations(ccs []imdp.ChannelConfiguration) []gompeg.Descriptor {
	return p.slots(channelConfigurationElements(ccs))
}

func (p *passthrough) roleSlots(raws []string) []*gompeg.Descriptor {
	var out []*gompeg.Descriptor
	for _, d := range p.slots(raws) {
		d := d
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
