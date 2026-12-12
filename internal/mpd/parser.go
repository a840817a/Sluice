// Package mpd handles parsing of origin MPD files into our internal model.
package mpd

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"strings"
	"time"

	gompeg "github.com/unki2aut/go-mpd"
	"github.com/unki2aut/go-xsd-types"
)

// PresentationType distinguishes live (dynamic) from VOD (static) MPDs.
type PresentationType string

const (
	PresentationStatic  PresentationType = "static"
	PresentationDynamic PresentationType = "dynamic"
)

// MediaType classifies an AdaptationSet.
type MediaType string

const (
	MediaVideo   MediaType = "video"
	MediaAudio   MediaType = "audio"
	MediaText    MediaType = "text"
	MediaUnknown MediaType = "unknown"
)

// ParsedMPD is our internal representation of an origin MPD.
type ParsedMPD struct {
	Type                      PresentationType
	AvailabilityStartTime     time.Time // only meaningful for dynamic
	MinimumUpdatePeriod       time.Duration
	TimeShiftBufferDepth      time.Duration
	MediaPresentationDuration time.Duration // only for static
	BaseURL                   string        // primary <BaseURL> (index 0)
	AltBaseURLs               []string      // fallback <BaseURL> elements (index 1+)

	Periods []*ParsedPeriod

	// Raw preserves the original go-mpd struct for fields we don't otherwise use.
	Raw *gompeg.MPD
}

// ParsedPeriod is one Period within an MPD.
type ParsedPeriod struct {
	ID             string
	Start          time.Duration
	Duration       time.Duration
	BaseURL        string   // primary <BaseURL>
	AltBaseURLs    []string // fallback <BaseURL> elements (index 1+)
	AdaptationSets []*ParsedAdaptationSet

	// The addressing the Period itself declares, which its AdaptationSets
	// and Representations inherit (they already hold the result, in their
	// own SegTemplate, SegList and SegBase).
	SegTemplate *ParsedSegmentTemplate
	SegList     *ParsedSegmentList
	SegBase     *ParsedSegmentBase
}

// Accessibility is one <Accessibility> descriptor of an AdaptationSet.
type Accessibility struct {
	ID, SchemeIDURI, Value string
}

// Label is one <Label> element of an AdaptationSet: the text a player shows
// for the track, and the id and lang the origin gave it.
type Label struct {
	ID, Lang, Text string
}

// ChannelConfiguration is one <AudioChannelConfiguration> descriptor, of an
// AdaptationSet or of a Representation.
type ChannelConfiguration struct {
	ID, SchemeIDURI, Value string
}

// ParsedAdaptationSet is one AdaptationSet.
type ParsedAdaptationSet struct {
	ID          string
	MediaType   MediaType
	MimeType    string
	Lang        string
	BaseURL     string   // primary <BaseURL>
	AltBaseURLs []string // fallback <BaseURL> elements (index 1+)
	// Roles are the source's <Role> elements (e.g. subtitle, main).
	Roles []*gompeg.Descriptor
	// Accessibility holds the source's <Accessibility> elements (audio
	// description, CEA-608 caption signalling). go-mpd does not model them.
	Accessibility []Accessibility
	// Labels holds the source's <Label> elements in document order, those
	// with no text left out. go-mpd does not model them.
	Labels []Label
	// ChannelConfigurations holds the AdaptationSet's own
	// <AudioChannelConfiguration> elements, those without a schemeIdUri
	// left out. A Representation's are on the Representation.
	ChannelConfigurations []ChannelConfiguration
	// ParsedContentProtections are the AdaptationSet's own ContentProtection
	// elements; a Representation's are on the Representation.
	ParsedContentProtections []ParsedContentProtection
	Representations          []*ParsedRepresentation

	// The AdaptationSet's own SegmentTemplate, with the attributes it does
	// not state taken from the Period's (see inheritFromPeriod).
	SegTemplate *ParsedSegmentTemplate
	// SegList is non-nil when the AdaptationSet uses <SegmentList>, merged
	// the same way.
	SegList *ParsedSegmentList
	// SegBase is non-nil when the AdaptationSet uses <SegmentBase>, merged
	// the same way.
	SegBase *ParsedSegmentBase
}

// Protected reports whether as or any of its Representations carries
// ContentProtection.
func (as *ParsedAdaptationSet) Protected() bool {
	if len(as.ParsedContentProtections) > 0 {
		return true
	}
	for _, rep := range as.Representations {
		if len(rep.ParsedContentProtections) > 0 {
			return true
		}
	}
	return false
}

// ParsedRepresentation is one Representation inside an AdaptationSet.
type ParsedRepresentation struct {
	ID          string
	Bandwidth   uint64
	Width       uint64
	Height      uint64
	Codecs      string
	MimeType    string   // inherits from AdaptationSet if empty
	BaseURL     string   // primary <BaseURL>
	AltBaseURLs []string // fallback <BaseURL> elements (index 1+)

	// Rep-level SegmentTemplate overrides AdaptationSet-level if present.
	SegTemplate *ParsedSegmentTemplate
	// SegList overrides AS-level if present.
	SegList *ParsedSegmentList
	// SegBase overrides AS-level if present.
	SegBase *ParsedSegmentBase

	// ParsedContentProtections are the Representation's own ContentProtection
	// elements.
	ParsedContentProtections []ParsedContentProtection

	// ChannelConfigurations are the Representation's own
	// <AudioChannelConfiguration> elements.
	ChannelConfigurations []ChannelConfiguration
}

// ContentProtectionSystem identifies the DRM system signaled by a
// ContentProtection element.
type ContentProtectionSystem string

const (
	ContentProtectionUnknown   ContentProtectionSystem = "unknown"
	ContentProtectionCENC      ContentProtectionSystem = "cenc"
	ContentProtectionPlayReady ContentProtectionSystem = "playready"
	ContentProtectionWidevine  ContentProtectionSystem = "widevine"
)

// ParsedContentProtection is the structured form of a ContentProtection XML
// element. RawXML is kept so callers can still round-trip the original element
// when namespace-sensitive children such as cenc:pssh are present.
type ParsedContentProtection struct {
	System      ContentProtectionSystem
	SchemeIDURI string
	Value       string
	DefaultKID  string
	PSSHs       []string
	MSPRPros    []string
	// RawXML is the source bytes of the element, so namespace-prefixed
	// attributes and children (cenc:default_KID, cenc:pssh, mspr:pro) keep
	// their literal prefixes: DRM tools match on them.
	//
	// A prefix the element borrows from an ancestor is declared on the
	// element itself, unless it is cenc or mspr bound to NamespaceCENC or
	// NamespaceMSPR: the documents RawXML is written into declare those two
	// on their root.
	RawXML string
}

// ParsedSegmentTemplate holds the info needed to compute segment URLs and numbers.
type ParsedSegmentTemplate struct {
	presentationTimeOffsetSet bool
	startNumberSet            bool // StartNumber came from the attribute, not the default of 1
	Timescale                 uint64
	Duration                  uint64 // per-segment duration in timescale units; 0 if using SegmentTimeline
	StartNumber               uint64
	PresentationTimeOffset    uint64 // maps segment numbers to media time; 0 if not set
	Media                     string // e.g. "manifest_6m_$Number%09d$.mp4"
	Init                      string // e.g. "manifest_6minit.mp4"

	// SegmentTimeline entries (nil for number-based templates)
	Timeline []SegmentTimelineEntry
}

// SegmentTimelineEntry represents one <S> element.
type SegmentTimelineEntry struct {
	T uint64 // presentation time
	D uint64 // duration
	R int64  // repeat count (-1 = infinite)
}

// ParsedSegmentList describes an explicit segment list (<SegmentList>).
// Segments are numbered from StartNumber (default 1).
type ParsedSegmentList struct {
	presentationTimeOffsetSet bool
	PresentationTimeOffset    uint64
	Timescale                 uint64
	Duration                  uint64 // per-segment duration in timescale units (0 = not specified)
	StartNumber               uint64 // first segment number (default 1)
	InitURL                   string // from <Initialization sourceURL="...">; empty = none
	InitRange                 string // byte range ("start-end") if init is a range within BaseURL
	Segments                  []SegmentListEntry
}

// SegmentListEntry is one <SegmentURL> inside a SegmentList.
type SegmentListEntry struct {
	URL        string // from media="..."; may be empty (use BaseURL)
	MediaRange string // byte range ("start-end"); non-empty only for byte-range access
}

// ParsedSegmentBase describes a single-file representation (<SegmentBase>).
// The actual file URL comes from the nearest <BaseURL> element in scope.
type ParsedSegmentBase struct {
	presentationTimeOffsetSet bool
	PresentationTimeOffset    uint64
	Timescale                 uint32
	IndexRange                string // byte range of the sidx box, e.g. "0-836"
	InitRange                 string // byte range of the init (moov) segment, e.g. "0-698"
}

// statesAddressing reports that r has a SegmentTemplate, SegmentList or
// SegmentBase of its own. It then inherits from its AdaptationSet only
// attributes of the kinds it states: the AdaptationSet's element of another
// kind does not displace it.
func (r *ParsedRepresentation) statesAddressing() bool {
	return r.SegTemplate != nil || r.SegList != nil || r.SegBase != nil
}

// effectiveTemplate returns a merged SegmentTemplate: rep-level fields take
// precedence, but any zero-value fields fall back to the AdaptationSet level.
// This handles the common pattern where timescale sits on the AdaptationSet
// but media/initialization sit on each Representation.
func (r *ParsedRepresentation) effectiveTemplate(parent *ParsedAdaptationSet) *ParsedSegmentTemplate {
	if r.SegTemplate == nil && r.statesAddressing() {
		return nil
	}
	return mergeTemplate(r.SegTemplate, parent.SegTemplate)
}

// mergeTemplate is child with every attribute it does not state, and its
// SegmentTimeline if it has none, taken from parent. Either may be nil. The
// default @timescale is not applied here (see Addressing).
func mergeTemplate(child, parent *ParsedSegmentTemplate) *ParsedSegmentTemplate {
	if child == nil {
		return parent
	}
	if parent == nil {
		return child
	}
	merged := *child
	if !merged.presentationTimeOffsetSet && merged.PresentationTimeOffset == 0 {
		merged.PresentationTimeOffset = parent.PresentationTimeOffset
	}
	if merged.Timescale == 0 {
		merged.Timescale = parent.Timescale
	}
	if merged.Duration == 0 {
		merged.Duration = parent.Duration
	}
	if !merged.startNumberSet {
		merged.StartNumber = parent.StartNumber
	}
	if merged.Media == "" {
		merged.Media = parent.Media
	}
	if merged.Init == "" {
		merged.Init = parent.Init
	}
	if len(merged.Timeline) == 0 {
		merged.Timeline = parent.Timeline
	}
	return &merged
}

// effectiveSegmentList returns the rep-level SegmentList if present,
// otherwise the AS-level one. Rep-level addressing inherits absent timing
// attributes from its parent.
func (r *ParsedRepresentation) effectiveSegmentList(parent *ParsedAdaptationSet) *ParsedSegmentList {
	if r.SegList == nil && r.statesAddressing() {
		return nil
	}
	return mergeSegmentList(r.SegList, parent.SegList)
}

// mergeSegmentList is child, with the timescale and presentationTimeOffset
// it does not state taken from parent. Either may be nil.
func mergeSegmentList(child, parent *ParsedSegmentList) *ParsedSegmentList {
	if child == nil {
		return parent
	}
	if parent == nil {
		return child
	}
	merged := *child
	if merged.Timescale == 0 {
		merged.Timescale = parent.Timescale
	}
	if !merged.presentationTimeOffsetSet && merged.PresentationTimeOffset == 0 {
		merged.PresentationTimeOffset = parent.PresentationTimeOffset
	}
	return &merged
}

// effectiveSegmentBase returns the rep-level SegmentBase if present,
// otherwise the AS-level one. Rep-level addressing inherits absent timing
// attributes from its parent.
func (r *ParsedRepresentation) effectiveSegmentBase(parent *ParsedAdaptationSet) *ParsedSegmentBase {
	if r.SegBase == nil && r.statesAddressing() {
		return nil
	}
	return mergeSegmentBase(r.SegBase, parent.SegBase)
}

// mergeSegmentBase is child, with the timescale and presentationTimeOffset
// it does not state taken from parent. Either may be nil.
func mergeSegmentBase(child, parent *ParsedSegmentBase) *ParsedSegmentBase {
	if child == nil {
		return parent
	}
	if parent == nil {
		return child
	}
	merged := *child
	if merged.Timescale == 0 {
		merged.Timescale = parent.Timescale
	}
	if !merged.presentationTimeOffsetSet && merged.PresentationTimeOffset == 0 {
		merged.PresentationTimeOffset = parent.PresentationTimeOffset
	}
	return &merged
}

// lastSegmentNumber computes the expected last segment number for a static MPD
// given the period duration. It returns 0 when the period holds no segments.
func (t *ParsedSegmentTemplate) lastSegmentNumber(periodDuration time.Duration) uint64 {
	if t.Duration == 0 || t.Timescale == 0 || periodDuration <= 0 {
		return 0
	}
	totalTicks := uint64(periodDuration.Seconds() * float64(t.Timescale))
	count := uint64(math.Ceil(float64(totalTicks) / float64(t.Duration)))
	if count == 0 {
		// A period shorter than a single tick rounds to no segments. Falling
		// through would compute StartNumber-1, which wraps to MaxUint64 for
		// startNumber="0" and hands discovery an unbounded segment range.
		return 0
	}
	return t.StartNumber + count - 1
}

// segmentURL expands the media template for a given segment number and
// presentation time. Handles $Number$, $Number%09d$, $Time$, $Time%09d$,
// and $RepresentationID$ substitutions.
//
// segTime is used for $Time$ and is the segment's presentation start time in
// timescale units (from the SegmentTimeline @t value). For number-based
// templates (no SegmentTimeline) segTime should be 0 as $Time$ is not valid.
func (t *ParsedSegmentTemplate) segmentURL(segNo, segTime uint64, repID string) string {
	return expandTemplate(t.Media, segNo, segTime, repID)
}

// initURL expands the initialization template.
func (t *ParsedSegmentTemplate) initURL(repID string) string {
	return expandTemplate(t.Init, 0, 0, repID)
}

func expandTemplate(tmpl string, segNo, segTime uint64, repID string) string {
	s := strings.ReplaceAll(tmpl, "$RepresentationID$", repID)
	s = expandVarUint(s, "Number", segNo)
	s = expandVarUint(s, "Time", segTime)
	return s
}

// expandVarUint replaces the first occurrence of "$Name$" or "$Name%fmt$"
// in s with the formatted value of val.
func expandVarUint(s, name string, val uint64) string {
	prefix := "$" + name
	i := strings.Index(s, prefix)
	if i < 0 {
		return s
	}
	// rest starts immediately after "$Name"
	rest := s[i+len(prefix):]
	if len(rest) == 0 {
		return s
	}
	end := strings.Index(rest, "$")
	if end < 0 {
		return s
	}
	fmtStr := rest[:end] // "" → plain decimal; "%09d" → padded
	var formatted string
	if fmtStr == "" {
		formatted = fmt.Sprintf("%d", val)
	} else {
		formatted = fmt.Sprintf(fmtStr, val)
	}
	return s[:i] + formatted + rest[end+1:]
}

// ────────────────────────────────────────────────────────────────────────────
// Raw XML helpers for SegmentList / SegmentBase
// (go-mpd does not expose these elements, so we parse them ourselves)
// ────────────────────────────────────────────────────────────────────────────

// extMPD mirrors the MPD XML structure just enough to extract SegmentList,
// SegmentBase, and Representation-level BaseURL values that go-mpd ignores.
type extMPD struct {
	Periods []extPeriod `xml:"Period"`
}

type extPeriod struct {
	SegTemplate    tolerant[gompeg.SegmentTemplate] `xml:"SegmentTemplate"`
	SegList        tolerant[extSegmentList]         `xml:"SegmentList"`
	SegBase        tolerant[extSegmentBase]         `xml:"SegmentBase"`
	AdaptationSets []extAS                          `xml:"AdaptationSet"`
}

// tolerant is an element read on its own: one that cannot be decoded is nil
// and does not fail the decoding of what surrounds it, which a Period-level
// element must not do to the AdaptationSets below it.
type tolerant[T any] struct{ V *T }

func (t *tolerant[T]) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	toks := sliceTokens{start.Copy()}
	for depth := 1; depth > 0; {
		tok, err := d.Token()
		if err != nil {
			return err
		}
		switch tok.(type) {
		case xml.StartElement:
			depth++
		case xml.EndElement:
			depth--
		}
		toks = append(toks, xml.CopyToken(tok))
	}
	var v T
	if xml.NewTokenDecoder(&toks).Decode(&v) == nil {
		t.V = &v
	}
	return nil
}

// sliceTokens replays the tokens of one element.
type sliceTokens []xml.Token

func (s *sliceTokens) Token() (xml.Token, error) {
	if len(*s) == 0 {
		return nil, io.EOF
	}
	tok := (*s)[0]
	*s = (*s)[1:]
	return tok, nil
}

type extAS struct {
	Accessibility  []extAccessibility `xml:"Accessibility"`
	Labels         []extLabel         `xml:"Label"`
	ChannelConfigs []extChannelConfig `xml:"AudioChannelConfiguration"`
	SegList        *extSegmentList    `xml:"SegmentList"`
	SegBase        *extSegmentBase    `xml:"SegmentBase"`
	Reps           []extRep           `xml:"Representation"`
}

type extLabel struct {
	ID   string `xml:"id,attr"`
	Lang string `xml:"lang,attr"`
	Text string `xml:",chardata"`
}

type extChannelConfig struct {
	ID          string `xml:"id,attr"`
	SchemeIDURI string `xml:"schemeIdUri,attr"`
	Value       string `xml:"value,attr"`
}

// channelConfigurations converts the elements that name a scheme: without
// one a configuration says nothing a player can read.
func channelConfigurations(in []extChannelConfig) []ChannelConfiguration {
	var out []ChannelConfiguration
	for _, c := range in {
		if c.SchemeIDURI != "" {
			out = append(out, ChannelConfiguration(c))
		}
	}
	return out
}

type extAccessibility struct {
	ID          string `xml:"id,attr"`
	SchemeIDURI string `xml:"schemeIdUri,attr"`
	Value       string `xml:"value,attr"`
}

type extRep struct {
	// MimeType is read here because go-mpd's Representation has no field
	// for it.
	MimeType       string             `xml:"mimeType,attr"`
	ChannelConfigs []extChannelConfig `xml:"AudioChannelConfiguration"`
	SegList        *extSegmentList    `xml:"SegmentList"`
	SegBase        *extSegmentBase    `xml:"SegmentBase"`
}

type extSegmentList struct {
	PresentationTimeOffset *uint64     `xml:"presentationTimeOffset,attr"`
	Timescale              uint64      `xml:"timescale,attr"`
	Duration               uint64      `xml:"duration,attr"`
	StartNumber            uint64      `xml:"startNumber,attr"`
	Init                   *extInit    `xml:"Initialization"`
	Segments               []extSegURL `xml:"SegmentURL"`
}

type extSegmentBase struct {
	PresentationTimeOffset *uint64  `xml:"presentationTimeOffset,attr"`
	Timescale              uint32   `xml:"timescale,attr"`
	IndexRange             string   `xml:"indexRange,attr"`
	Init                   *extInit `xml:"Initialization"`
}

type extInit struct {
	SourceURL string `xml:"sourceURL,attr"`
	Range     string `xml:"range,attr"`
}

type extSegURL struct {
	Media      string `xml:"media,attr"`
	MediaRange string `xml:"mediaRange,attr"`
}

func parseExtMPD(data []byte) extMPD {
	var ext extMPD
	// Best-effort — failures are silently ignored; callers treat nil as absent.
	_ = xml.Unmarshal(data, &ext)
	return ext
}

func convertSegmentList(e *extSegmentList) *ParsedSegmentList {
	if e == nil {
		return nil
	}
	sl := &ParsedSegmentList{
		Timescale:   e.Timescale,
		Duration:    e.Duration,
		StartNumber: e.StartNumber,
	}
	if e.PresentationTimeOffset != nil {
		sl.PresentationTimeOffset = *e.PresentationTimeOffset
		sl.presentationTimeOffsetSet = true
	}
	if sl.StartNumber == 0 {
		sl.StartNumber = 1
	}
	if e.Init != nil {
		sl.InitURL = e.Init.SourceURL
		sl.InitRange = e.Init.Range
	}
	for _, s := range e.Segments {
		sl.Segments = append(sl.Segments, SegmentListEntry{
			URL:        s.Media,
			MediaRange: s.MediaRange,
		})
	}
	return sl
}

func convertSegmentBase(e *extSegmentBase) *ParsedSegmentBase {
	if e == nil {
		return nil
	}
	sb := &ParsedSegmentBase{
		Timescale:  e.Timescale,
		IndexRange: e.IndexRange,
	}
	if e.PresentationTimeOffset != nil {
		sb.PresentationTimeOffset = *e.PresentationTimeOffset
		sb.presentationTimeOffsetSet = true
	}
	if e.Init != nil {
		sb.InitRange = e.Init.Range
	}
	return sb
}

// ────────────────────────────────────────────────────────────────────────────
// Parse
// ────────────────────────────────────────────────────────────────────────────

// Parse decodes raw MPD bytes and returns our internal ParsedMPD.
func Parse(data []byte) (*ParsedMPD, error) {
	raw := &gompeg.MPD{}
	if err := raw.Decode(data); err != nil {
		return nil, fmt.Errorf("mpd decode: %w", err)
	}

	// Extract raw ContentProtection XML strings before go-mpd drops the
	// namespace-prefixed children (mspr:pro, cenc:pssh, cenc:default_KID).
	rawCPs := extractRawContentProtections(data)

	// Extract SegmentList / SegmentBase (not supported by go-mpd).
	ext := parseExtMPD(data)

	p := &ParsedMPD{Raw: raw}

	// Presentation type
	if raw.Type != nil && *raw.Type == "dynamic" {
		p.Type = PresentationDynamic
	} else {
		p.Type = PresentationStatic
	}

	// Timings
	if raw.AvailabilityStartTime != nil {
		p.AvailabilityStartTime = xsdDateTimeToTime(raw.AvailabilityStartTime)
	}
	if raw.MinimumUpdatePeriod != nil {
		p.MinimumUpdatePeriod = xsdDurationToGo(raw.MinimumUpdatePeriod)
	}
	if raw.TimeShiftBufferDepth != nil {
		p.TimeShiftBufferDepth = xsdDurationToGo(raw.TimeShiftBufferDepth)
	}
	if raw.MediaPresentationDuration != nil {
		p.MediaPresentationDuration = xsdDurationToGo(raw.MediaPresentationDuration)
	}

	// MPD-level BaseURL (primary + alternates for multi-CDN fallback)
	if len(raw.BaseURL) > 0 {
		p.BaseURL = raw.BaseURL[0].Value
		for _, bu := range raw.BaseURL[1:] {
			p.AltBaseURLs = append(p.AltBaseURLs, bu.Value)
		}
	}

	// Periods
	asIdx := 0
	for pi, rp := range raw.Period {
		var extPeriod *extPeriod
		if pi < len(ext.Periods) {
			extPeriod = &ext.Periods[pi]
		}
		pp, err := parsePeriod(rp, rawCPs, &asIdx, extPeriod)
		if err != nil {
			return nil, err
		}
		p.Periods = append(p.Periods, pp)
	}

	return p, nil
}

func parsePeriod(rp *gompeg.Period, rawCPs []rawASCPs, asIdx *int, ext *extPeriod) (*ParsedPeriod, error) {
	pp := &ParsedPeriod{}
	if rp.ID != nil {
		pp.ID = *rp.ID
	}
	if rp.Start != nil {
		pp.Start = xsdDurationToGo(rp.Start)
	}
	if rp.Duration != nil {
		pp.Duration = xsdDurationToGo(rp.Duration)
	}
	if len(rp.BaseURL) > 0 {
		pp.BaseURL = rp.BaseURL[0].Value
		for _, bu := range rp.BaseURL[1:] {
			pp.AltBaseURLs = append(pp.AltBaseURLs, bu.Value)
		}
	}

	if ext != nil {
		if ext.SegTemplate.V != nil {
			pp.SegTemplate = parseSegmentTemplate(ext.SegTemplate.V)
		}
		pp.SegList = convertSegmentList(ext.SegList.V)
		pp.SegBase = convertSegmentBase(ext.SegBase.V)
	}

	for i, as := range rp.AdaptationSets {
		var myCPs rawASCPs
		if *asIdx < len(rawCPs) {
			myCPs = rawCPs[*asIdx]
		}
		*asIdx++
		var extAS *extAS
		if ext != nil && i < len(ext.AdaptationSets) {
			extAS = &ext.AdaptationSets[i]
		}
		pas, err := parseAdaptationSet(as, i, myCPs, extAS)
		if err != nil {
			return nil, err
		}
		inheritFromPeriod(pp, pas)
		pp.AdaptationSets = append(pp.AdaptationSets, pas)
	}
	return pp, nil
}

// inheritFromPeriod gives pas, and its Representations, the addressing pp
// declares. A level that states an element of its own does not inherit one
// of another kind: the Period's SegmentTemplate does not displace an
// AdaptationSet's SegmentList. It inherits attributes of the same kind. A
// level that states none takes all the Period's.
func inheritFromPeriod(pp *ParsedPeriod, pas *ParsedAdaptationSet) {
	if pas.SegTemplate != nil || pas.SegList != nil || pas.SegBase != nil {
		if pas.SegTemplate != nil {
			pas.SegTemplate = mergeTemplate(pas.SegTemplate, pp.SegTemplate)
		}
		if pas.SegList != nil {
			pas.SegList = mergeSegmentList(pas.SegList, pp.SegList)
		}
		if pas.SegBase != nil {
			pas.SegBase = mergeSegmentBase(pas.SegBase, pp.SegBase)
		}
		return
	}
	// The AdaptationSet states none, so what is inherited goes to each
	// Representation, which a Representation's own element of another
	// kind then overrides.
	for _, r := range pas.Representations {
		own := r.SegTemplate != nil || r.SegList != nil || r.SegBase != nil
		if r.SegTemplate != nil || !own {
			r.SegTemplate = mergeTemplate(r.SegTemplate, pp.SegTemplate)
		}
		if r.SegList != nil || !own {
			r.SegList = mergeSegmentList(r.SegList, pp.SegList)
		}
		if r.SegBase != nil || !own {
			r.SegBase = mergeSegmentBase(r.SegBase, pp.SegBase)
		}
	}
}

func parseAdaptationSet(as *gompeg.AdaptationSet, idx int, rawCPs rawASCPs, ext *extAS) (*ParsedAdaptationSet, error) {
	pas := &ParsedAdaptationSet{
		ID:                       fmt.Sprintf("%d", idx),
		MimeType:                 as.MimeType,
		Roles:                    as.Role,
		ParsedContentProtections: parseRawContentProtections(rawCPs.AS),
	}
	if as.Lang != nil {
		pas.Lang = *as.Lang
	}
	if len(as.BaseURL) > 0 {
		pas.BaseURL = as.BaseURL[0].Value
		for _, bu := range as.BaseURL[1:] {
			pas.AltBaseURLs = append(pas.AltBaseURLs, bu.Value)
		}
	}
	if as.SegmentTemplate != nil {
		pas.SegTemplate = parseSegmentTemplate(as.SegmentTemplate)
	}
	if ext != nil {
		for _, a := range ext.Accessibility {
			pas.Accessibility = append(pas.Accessibility, Accessibility(a))
		}
		for _, l := range ext.Labels {
			if strings.TrimSpace(l.Text) != "" {
				pas.Labels = append(pas.Labels, Label(l))
			}
		}
		pas.ChannelConfigurations = channelConfigurations(ext.ChannelConfigs)
		pas.SegList = convertSegmentList(ext.SegList)
		pas.SegBase = convertSegmentBase(ext.SegBase)
	}

	for i, rep := range as.Representations {
		var extRep *extRep
		if ext != nil && i < len(ext.Reps) {
			extRep = &ext.Reps[i]
		}
		pr := parseRepresentation(&rep, as.MimeType, extRep)
		if i < len(rawCPs.Reps) && len(rawCPs.Reps[i]) > 0 {
			pr.ParsedContentProtections = parseRawContentProtections(rawCPs.Reps[i])
		}
		pas.Representations = append(pas.Representations, pr)
	}
	var asCodecs string
	if as.Codecs != nil {
		asCodecs = *as.Codecs
	}
	pas.MediaType = inferMediaType(as.MimeType, as.ContentType, asCodecs, pas.Representations)
	return pas, nil
}

func parseRepresentation(r *gompeg.Representation, parentMime string, ext *extRep) *ParsedRepresentation {
	pr := &ParsedRepresentation{MimeType: parentMime}
	if r.ID != nil {
		pr.ID = *r.ID
	}
	if r.Bandwidth != nil {
		pr.Bandwidth = *r.Bandwidth
	}
	if r.Width != nil {
		pr.Width = *r.Width
	}
	if r.Height != nil {
		pr.Height = *r.Height
	}
	if r.Codecs != nil {
		pr.Codecs = *r.Codecs
	}
	if r.SegmentTemplate != nil {
		pr.SegTemplate = parseSegmentTemplate(r.SegmentTemplate)
	}
	if len(r.BaseURL) > 0 {
		pr.BaseURL = r.BaseURL[0].Value
		for _, bu := range r.BaseURL[1:] {
			pr.AltBaseURLs = append(pr.AltBaseURLs, bu.Value)
		}
	}
	if ext != nil {
		if ext.MimeType != "" {
			pr.MimeType = ext.MimeType
		}
		pr.ChannelConfigurations = channelConfigurations(ext.ChannelConfigs)
		pr.SegList = convertSegmentList(ext.SegList)
		pr.SegBase = convertSegmentBase(ext.SegBase)
	}
	return pr
}

func parseSegmentTemplate(st *gompeg.SegmentTemplate) *ParsedSegmentTemplate {
	pst := &ParsedSegmentTemplate{}
	if st.Timescale != nil {
		pst.Timescale = *st.Timescale
	}
	if st.Duration != nil {
		pst.Duration = *st.Duration
	}
	if st.StartNumber != nil {
		pst.StartNumber = *st.StartNumber
		pst.startNumberSet = true
	} else {
		pst.StartNumber = 1
	}
	if st.PresentationTimeOffset != nil {
		pst.PresentationTimeOffset = *st.PresentationTimeOffset
		pst.presentationTimeOffsetSet = true
	}
	if st.Media != nil {
		pst.Media = *st.Media
	}
	if st.Initialization != nil {
		pst.Init = *st.Initialization
	}
	if st.SegmentTimeline != nil {
		for _, s := range st.SegmentTimeline.S {
			entry := SegmentTimelineEntry{D: s.D}
			if s.T != nil {
				entry.T = *s.T
			}
			if s.R != nil {
				entry.R = *s.R
			}
			pst.Timeline = append(pst.Timeline, entry)
		}
	}
	return pst
}

func xsdDurationToGo(d *xsd.Duration) time.Duration {
	if d == nil {
		return 0
	}
	ns, err := d.ToNanoseconds()
	if err != nil {
		return 0
	}
	return time.Duration(ns)
}

func xsdDateTimeToTime(dt *xsd.DateTime) time.Time {
	if dt == nil {
		return time.Time{}
	}
	return time.Time(*dt)
}

// inferMediaType classifies an AdaptationSet. Its own contentType and
// mimeType decide first. Otherwise each Representation is classified by its
// mimeType, or for application/mp4 by its codecs (the AdaptationSet's when it
// has none), and the AdaptationSet takes their type only if all agree.
func inferMediaType(mimeType string, contentType *string, asCodecs string, reps []*ParsedRepresentation) MediaType {
	if contentType != nil {
		switch *contentType {
		case "video":
			return MediaVideo
		case "audio":
			return MediaAudio
		case "text":
			return MediaText
		}
	}
	if mt := mediaTypeOfMime(mimeType); mt != MediaUnknown {
		return mt
	}
	agreed := MediaUnknown
	for i, r := range reps {
		mt := mediaTypeOfMime(r.MimeType)
		if mt == MediaUnknown && r.MimeType == "application/mp4" {
			codecs := r.Codecs
			if codecs == "" {
				codecs = asCodecs
			}
			mt = mediaTypeOfCodecs(codecs)
		}
		if mt == MediaUnknown || (i > 0 && mt != agreed) {
			return MediaUnknown
		}
		agreed = mt
	}
	return agreed
}

// codecMediaTypes maps the sample entry that starts an RFC 6381 codec string
// to its media type.
var codecMediaTypes = map[string]MediaType{
	"avc1": MediaVideo, "avc3": MediaVideo, "hvc1": MediaVideo, "hev1": MediaVideo,
	"av01": MediaVideo, "vp08": MediaVideo, "vp09": MediaVideo,
	"mp4a": MediaAudio, "ac-3": MediaAudio, "ec-3": MediaAudio, "ac-4": MediaAudio,
	"opus": MediaAudio, "Opus": MediaAudio, "flac": MediaAudio, "fLaC": MediaAudio,
	"stpp": MediaText, "wvtt": MediaText,
}

// mediaTypeOfCodecs returns the media type every codec in a codecs attribute
// names, or MediaUnknown when one is unrecognised or they name different
// types.
func mediaTypeOfCodecs(codecs string) MediaType {
	agreed := MediaUnknown
	for i, c := range strings.Split(codecs, ",") {
		entry, _, _ := strings.Cut(strings.TrimSpace(c), ".")
		mt, ok := codecMediaTypes[entry]
		if !ok || (i > 0 && mt != agreed) {
			return MediaUnknown
		}
		agreed = mt
	}
	return agreed
}

func mediaTypeOfMime(mimeType string) MediaType {
	switch {
	case strings.HasPrefix(mimeType, "video/"):
		return MediaVideo
	case strings.HasPrefix(mimeType, "audio/"):
		return MediaAudio
	case strings.HasPrefix(mimeType, "text/"):
		return MediaText
	}
	return MediaUnknown
}

// Namespaces the generated manifests declare on their root element, so that
// ContentProtection elements copied from the source can use the cenc: and
// mspr: prefixes without declaring them.
const (
	NamespaceCENC = "urn:mpeg:cenc:2013"
	NamespaceMSPR = "urn:microsoft:playready"
)

// rawASCPs is the source bytes of the ContentProtection elements of one
// AdaptationSet: its own, and each of its Representations' in Representation
// order.
type rawASCPs struct {
	AS   []string
	Reps [][]string
}

// extractRawContentProtections returns the ContentProtection elements of
// each AdaptationSet in document order, each one as its source bytes (see
// ParsedContentProtection.RawXML). An element is kept only where go-mpd models
// one, as a child of an AdaptationSet or of a Representation, so these lists
// line up with the elements go-mpd models; one nested deeper is dropped.
//
// The bytes are sliced from the source rather than re-encoded: encoding/xml
// cannot write a prefix, so a round trip turns cenc:default_KID into
// _:default_KID and <cenc:pssh> into <pssh xmlns="urn:mpeg:cenc:2013">.
func extractRawContentProtections(data []byte) []rawASCPs {
	var result []rawASCPs
	var current rawASCPs
	inAS := false
	// scopes[i] holds the prefixes declared on the i-th open element, and
	// names[i] its local name.
	var scopes []map[string]string
	var names []string

	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = false
	dec.AutoClose = xml.HTMLAutoClose

	for {
		start := dec.InputOffset()
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local == "ContentProtection" && inAS {
				end, ok := skipElement(dec)
				if !ok {
					continue
				}
				raw := declareBorrowedPrefixes(data[start:end], scopes)
				switch parent := names[len(names)-1]; {
				case parent == "AdaptationSet":
					current.AS = append(current.AS, raw)
				case parent == "Representation" && len(current.Reps) > 0:
					last := len(current.Reps) - 1
					current.Reps[last] = append(current.Reps[last], raw)
				}
				continue
			}
			scopes = append(scopes, declaredPrefixes(t.Attr))
			names = append(names, t.Name.Local)
			switch t.Name.Local {
			case "AdaptationSet":
				inAS = true
				current = rawASCPs{}
			case "Representation":
				if inAS {
					current.Reps = append(current.Reps, nil)
				}
			}
		case xml.EndElement:
			if len(scopes) > 0 {
				scopes = scopes[:len(scopes)-1]
				names = names[:len(names)-1]
			}
			if t.Name.Local == "AdaptationSet" {
				result = append(result, current)
				inAS = false
				current = rawASCPs{}
			}
		}
	}
	return result
}

// skipElement consumes tokens up to and including the end of the element
// whose start was just read, and returns the input offset just past it.
func skipElement(dec *xml.Decoder) (int64, bool) {
	for depth := 1; depth > 0; {
		tok, err := dec.Token()
		if err != nil {
			return 0, false
		}
		switch tok.(type) {
		case xml.StartElement:
			depth++
		case xml.EndElement:
			depth--
		}
	}
	return dec.InputOffset(), true
}

// declaredPrefixes returns the prefix declarations (xmlns:p="uri") among attrs.
func declaredPrefixes(attrs []xml.Attr) map[string]string {
	var m map[string]string
	for _, a := range attrs {
		if a.Name.Space == "xmlns" {
			if m == nil {
				m = make(map[string]string)
			}
			m[a.Name.Local] = a.Value
		}
	}
	return m
}

// declareBorrowedPrefixes makes a copied element self-contained: every prefix
// it uses but does not declare itself is declared on its start tag, with the
// binding found in ancestors. cenc and mspr bound to their usual namespaces are
// left to the output document's root.
func declareBorrowedPrefixes(raw []byte, ancestors []map[string]string) string {
	elemName, borrowed := borrowedPrefixes(raw)
	var decls strings.Builder
	for _, prefix := range borrowed {
		uri, ok := lookupPrefix(ancestors, prefix)
		if !ok {
			continue // unbound in the source too; nothing to carry
		}
		if (prefix == "cenc" && uri == NamespaceCENC) || (prefix == "mspr" && uri == NamespaceMSPR) {
			continue
		}
		decls.WriteString(" xmlns:" + prefix + `="`)
		_ = xml.EscapeText(&decls, []byte(uri))
		decls.WriteString(`"`)
	}
	if decls.Len() == 0 {
		return string(raw)
	}
	at := len("<") + len(elemName)
	return string(raw[:at]) + decls.String() + string(raw[at:])
}

// borrowedPrefixes returns the element's qualified name and, in first-use
// order, the prefixes used within it that no element within it declares in
// scope.
func borrowedPrefixes(raw []byte) (string, []string) {
	var elemName string
	var borrowed []string
	seen := make(map[string]bool)
	var scopes []map[string]string

	use := func(prefix string) {
		if prefix == "" || prefix == "xmlns" || prefix == "xml" || seen[prefix] {
			return
		}
		if _, ok := lookupPrefix(scopes, prefix); ok {
			return
		}
		seen[prefix] = true
		borrowed = append(borrowed, prefix)
	}

	dec := xml.NewDecoder(bytes.NewReader(raw))
	dec.Strict = false
	for {
		tok, err := dec.RawToken()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if elemName == "" {
				elemName = t.Name.Local
				if t.Name.Space != "" {
					elemName = t.Name.Space + ":" + t.Name.Local
				}
			}
			scopes = append(scopes, declaredPrefixes(t.Attr))
			use(t.Name.Space)
			for _, a := range t.Attr {
				use(a.Name.Space)
			}
		case xml.EndElement:
			if len(scopes) > 0 {
				scopes = scopes[:len(scopes)-1]
			}
		}
	}
	return elemName, borrowed
}

// lookupPrefix resolves prefix against scopes, innermost last.
func lookupPrefix(scopes []map[string]string, prefix string) (string, bool) {
	for i := len(scopes) - 1; i >= 0; i-- {
		if uri, ok := scopes[i][prefix]; ok {
			return uri, true
		}
	}
	return "", false
}

func parseRawContentProtections(rawCPs []string) []ParsedContentProtection {
	out := make([]ParsedContentProtection, 0, len(rawCPs))
	for _, raw := range rawCPs {
		cp := parseRawContentProtection(raw)
		if cp.SchemeIDURI == "" && cp.RawXML == "" {
			continue
		}
		out = append(out, cp)
	}
	return out
}

func parseRawContentProtection(raw string) ParsedContentProtection {
	cp := ParsedContentProtection{
		System: ContentProtectionUnknown,
		RawXML: raw,
	}

	dec := xml.NewDecoder(strings.NewReader(raw))
	dec.Strict = false
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "ContentProtection":
				for _, attr := range t.Attr {
					switch attr.Name.Local {
					case "schemeIdUri":
						cp.SchemeIDURI = attr.Value
					case "value":
						cp.Value = attr.Value
					case "default_KID":
						cp.DefaultKID = attr.Value
					}
				}
				cp.System = ClassifyScheme(cp.SchemeIDURI)
			case "pssh":
				if text, ok := readElementText(dec, t.Name.Local); ok {
					cp.PSSHs = append(cp.PSSHs, strings.TrimSpace(text))
				}
			case "pro":
				if text, ok := readElementText(dec, t.Name.Local); ok {
					cp.MSPRPros = append(cp.MSPRPros, strings.TrimSpace(text))
				}
			}
		}
	}

	return cp
}

// ClassifyScheme maps a ContentProtection schemeIdUri to the DRM system it
// signals, returning ContentProtectionUnknown for anything unrecognised.
//
// It is exported because the manifest generator must make the same
// classification when deciding which ContentProtection elements to emit, and
// two copies of these UUIDs would be a silent DRM failure waiting to happen.
func ClassifyScheme(schemeIDURI string) ContentProtectionSystem {
	sid := strings.ToLower(schemeIDURI)
	switch {
	case strings.Contains(sid, "9a04f079-9840-4286-ab92-e65be0885f95") ||
		strings.Contains(sid, "microsoft:playready"):
		return ContentProtectionPlayReady
	case strings.Contains(sid, "edef8ba9-79d6-4ace-a3c8-27dcd51d21ed"):
		return ContentProtectionWidevine
	case strings.Contains(sid, "mp4protection"):
		return ContentProtectionCENC
	default:
		return ContentProtectionUnknown
	}
}

func readElementText(dec *xml.Decoder, _ string) (string, bool) {
	var b strings.Builder
	depth := 1
	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			return b.String(), false
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
		case xml.EndElement:
			depth--
		case xml.CharData:
			b.Write([]byte(t))
		}
	}
	return b.String(), true
}
