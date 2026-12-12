package manifest

import (
	"bytes"
	"encoding/xml"
	"errors"
	"strings"
	"time"

	gompeg "github.com/unki2aut/go-mpd"
	xsd "github.com/unki2aut/go-xsd-types"

	"github.com/a840817a/sluice/internal/gwurl"
	"github.com/a840817a/sluice/internal/index"
	imdp "github.com/a840817a/sluice/internal/mpd"
)

// Mode is the kind of MPD Generate writes.
type Mode uint8

const (
	// ModeLive is a dynamic MPD over a sliding window of published segments.
	ModeLive Mode = iota + 1
	// ModeStaticIngesting is a static source still being downloaded: served
	// as type="dynamic" with every published segment, so players keep
	// re-fetching as more segments become available.
	ModeStaticIngesting
	// ModeStatic is a static MPD that follows its origin.
	ModeStatic
	// ModeVOD is a static MPD of every published segment, after a live to VOD
	// transition.
	ModeVOD
)

// OutputMode decides the Mode of a channel from the type of its origin
// presentation and the channel's facts. VOD wins over a download still in
// progress, which wins over the origin's own type.
func OutputMode(origType imdp.PresentationType, vod, staticIngesting bool) Mode {
	switch {
	case vod:
		return ModeVOD
	case staticIngesting:
		return ModeStaticIngesting
	case origType == imdp.PresentationDynamic:
		return ModeLive
	default:
		return ModeStatic
	}
}

// GeneratorConfig controls how the gateway MPD is produced.
type GeneratorConfig struct {
	// GatewayBaseURL is the public base URL of this gateway, e.g. "https://gw.example.com"
	GatewayBaseURL string
	// ChannelID identifies the channel in the outbound URL paths.
	ChannelID string
	// LicenseURL is the gateway's PlayReady license proxy endpoint.
	LicenseURL string
	// WidevineLicenseURL is the gateway's Widevine license proxy endpoint.
	WidevineLicenseURL string
	// DisablePlayReady omits PlayReady ContentProtection and license URL rewriting.
	DisablePlayReady bool
	// DisableWidevine omits Widevine ContentProtection.
	DisableWidevine bool
	// Window is the live window of dynamic MPDs: its depth is the
	// timeShiftBufferDepth, and segments past its safe edge or before its
	// start are left out.
	Window index.Window
	// FallbackMinimumUpdatePeriod is used for dynamic MPDs when the origin
	// omits minimumUpdatePeriod or sets it to zero.
	FallbackMinimumUpdatePeriod time.Duration
	// Mode is what the manifest is: see OutputMode. The zero value is
	// rejected, so a caller cannot get a mode by forgetting to set one.
	Mode Mode
	// FinalDuration is the mediaPresentationDuration announced by the origin
	// static MPD at the moment of transition. When non-zero it takes precedence
	// over the duration computed by scanning the index, giving a more accurate
	// value when the final segments were not fully downloaded.
	FinalDuration time.Duration
	// StaticIngestStart is the wall-clock time when static ingestion began.
	// ModeStaticIngesting uses it as AvailabilityStartTime so clients have a
	// stable time anchor.
	StaticIngestStart time.Time
	// URLVersion is the version (gwurl.Versioned) of the segment and init
	// URLs of a period's representation. Nil versions none.
	URLVersion func(periodID, asID, repID string) uint64
	// Now is the wall clock used for publishTime. The zero value means
	// time.Now().UTC(), which is what every production caller wants; tests set
	// it so that generating the same input twice yields identical bytes.
	Now time.Time
}

// Generate builds a gateway MPD from the original parsed MPD and the current
// in-memory channel index.
//
// For static MPDs it outputs all PUBLISHED segments with their Gateway URLs.
// For dynamic MPDs it outputs only the sliding window of PUBLISHED segments.
func Generate(
	orig *imdp.ParsedMPD,
	snap index.Snapshot,
	cfg GeneratorConfig,
) ([]byte, error) {
	if cfg.Mode == 0 {
		return nil, errors.New("manifest: no output mode")
	}
	base := strings.TrimRight(cfg.GatewayBaseURL, "/")
	generatedAt := cfg.Now
	if generatedAt.IsZero() {
		generatedAt = time.Now().UTC()
	}

	profiles := "urn:mpeg:dash:profile:isoff-main:2011"
	if orig.Raw != nil && orig.Raw.Profiles != "" {
		profiles = orig.Raw.Profiles
	}
	m := &gompeg.MPD{
		Profiles:      profiles,
		MinBufferTime: xsdDurationPtr(2 * time.Second),
	}
	run := serveRun(orig, snap, cfg)

	mpdType := "static"
	switch cfg.Mode {
	case ModeLive:
		mpdType = "dynamic"
		now := xsd.DateTime(generatedAt)
		m.PublishTime = &now
		m.MinimumUpdatePeriod = xsdDurationPtr(dynamicMinimumUpdatePeriod(orig.MinimumUpdatePeriod, cfg.FallbackMinimumUpdatePeriod))
		if cfg.Window.Depth > 0 {
			m.TimeShiftBufferDepth = xsdDurationPtr(cfg.Window.Depth)
		}
		if !orig.AvailabilityStartTime.IsZero() {
			ast := xsd.DateTime(orig.AvailabilityStartTime)
			m.AvailabilityStartTime = &ast
		}
		if orig.Raw != nil && orig.Raw.SuggestedPresentationDelay != nil {
			m.SuggestedPresentationDelay = orig.Raw.SuggestedPresentationDelay
		}
	case ModeStaticIngesting:
		// Static source currently downloading: serve as dynamic so players
		// keep re-fetching the manifest and discover newly published segments.
		mpdType = "dynamic"
		now := xsd.DateTime(generatedAt)
		m.PublishTime = &now
		m.MinimumUpdatePeriod = xsdDurationPtr(dynamicMinimumUpdatePeriod(0, cfg.FallbackMinimumUpdatePeriod))
		// Large shift buffer lets players seek across the full downloaded range.
		m.TimeShiftBufferDepth = xsdDurationPtr(24 * time.Hour)
		ast := xsd.DateTime(cfg.StaticIngestStart.UTC())
		m.AvailabilityStartTime = &ast
	default:
		// Static or post-transition VOD: set mediaPresentationDuration.
		// For VOD mode, always prefer the index-scanned span (maxEndPTS-minStartPTS)
		// because the origin's static MPD may only reflect the last live window (~30s).
		// FinalDuration is used only as a fallback when the index is empty.
		var dur time.Duration
		switch cfg.Mode {
		case ModeVOD:
			dur = vodEnd(orig, run, cfg.FinalDuration)
		case ModeStatic:
			// The origin's duration is that of the whole presentation, which a
			// cut ends sooner: then it is measured on what is listed.
			dur = orig.MediaPresentationDuration
			if len(run.cut) > 0 {
				dur = vodDuration(orig, run)
			}
		}
		if dur > 0 {
			m.MediaPresentationDuration = xsdDurationPtr(dur)
		}
	}
	m.Type = &mpdType

	// BaseURL points all relative segment paths at the gateway.
	bu := base + "/"
	m.BaseURL = []*gompeg.BaseURL{{Value: bu}}

	xmlns := "urn:mpeg:dash:schema:mpd:2011"
	m.XMLNS = &xmlns

	// layout places a VOD's periods one after another (vodPeriodLayout); nil
	// keeps every period at the start its origin gave it.
	var layout map[string]time.Duration
	var layoutEnd time.Duration
	if cfg.Mode == ModeVOD {
		layout, layoutEnd = vodPeriodLayout(orig, run)
	}

	slots, err := newPassthrough(cfg)
	if err != nil {
		return nil, err
	}
	for _, served := range servedOutline(orig, run) {
		origPeriod := served.period
		period := &gompeg.Period{}
		if origPeriod.ID != "" {
			period.ID = &origPeriod.ID
		}
		if start, ok := layout[origPeriod.ID]; ok {
			period.Start = xsdDurationPtr(start)
		} else if origPeriod.Start >= 0 {
			period.Start = xsdDurationPtr(origPeriod.Start)
		}
		// In VOD mode the origin's static MPD may only reflect the last live
		// window (~30s), so skip its period duration; the segment timeline is authoritative.
		if (cfg.Mode == ModeStatic || cfg.Mode == ModeStaticIngesting) && origPeriod.Duration > 0 {
			period.Duration = xsdDurationPtr(origPeriod.Duration)
			if run.cut[origPeriod.ID] {
				// The origin's duration is that of the whole period; a static
				// source still downloading names none until it is whole.
				period.Duration = nil
				if span := periodSpan(run, origPeriod.ID); cfg.Mode == ModeStatic && span > 0 {
					period.Duration = xsdDurationPtr(span)
				}
			}
		}

		for _, set := range served.sets {
			as, err := buildAdaptationSet(orig, set, origPeriod, served.channelConfigurations, run, cfg, slots)
			if err != nil {
				return nil, err
			}
			period.AdaptationSets = append(period.AdaptationSets, as)
		}
		m.Period = append(m.Period, period)
	}

	if layoutEnd > 0 {
		m.MediaPresentationDuration = xsdDurationPtr(layoutEnd)
	}

	encoded, err := m.Encode()
	if err != nil {
		return nil, err
	}
	// go-mpd's MPD struct only has a single XMLNS field.
	// Inject the cenc and mspr namespace declarations so that prefixed child
	// elements (cenc:pssh, mspr:pro) are valid XML.
	encoded = injectNamespaces(encoded)

	// Go's encoding/xml silently drops namespace-prefixed element names
	// (mspr:pro, cenc:pssh, cenc:default_KID) inside Descriptor, so fill the
	// source elements go-mpd cannot write (ContentProtection, Accessibility)
	// are written as slots and filled here, with the PlayReady LA_URL
	// rewritten on the way.
	encoded, err = slots.fill(encoded)
	if err != nil {
		return nil, err
	}
	return encoded, nil
}

// adaptationSetMimeType is the mimeType the served AdaptationSet carries.
// An origin may give it only on its Representations (ffmpeg does), and
// go-mpd cannot write it there, so the Representations' common mimeType is
// lifted onto the AdaptationSet. Representations that disagree leave it as
// the origin wrote it.
func adaptationSetMimeType(as *imdp.ParsedAdaptationSet) string {
	if as.MimeType != "" || len(as.Representations) == 0 {
		return as.MimeType
	}
	mime := as.Representations[0].MimeType
	for _, rep := range as.Representations[1:] {
		if rep.MimeType != mime {
			return as.MimeType
		}
	}
	return mime
}

// outlinePeriod is a period of the origin description that a manifest lists,
// with the AdaptationSets of it that it lists.
type outlinePeriod struct {
	period *imdp.ParsedPeriod
	sets   []outlineSet
	// channelConfigurations says whether the manifest writes the period's
	// AudioChannelConfiguration elements: see servesChannelConfigurations.
	channelConfigurations bool
}

// outlineSet is an AdaptationSet a manifest lists, with the Representations of
// it that it lists.
type outlineSet struct {
	as   *imdp.ParsedAdaptationSet
	reps []*imdp.ParsedRepresentation
}

// servedOutline is what of orig a manifest over run lists: every
// Representation repServed keeps, every AdaptationSet left with one, and
// every period run does not drop that is left with one. Generate writes
// exactly this, and SignalledDRM reads its ContentProtection from it.
func servedOutline(orig *imdp.ParsedMPD, run servedRun) []outlinePeriod {
	var out []outlinePeriod
	for _, period := range orig.Periods {
		if run.dropped[period.ID] {
			continue
		}
		sp := outlinePeriod{period: period}
		for _, as := range period.AdaptationSets {
			set := outlineSet{as: as}
			for _, rep := range as.Representations {
				if repServed(orig, rep, as, period, run) {
					set.reps = append(set.reps, rep)
				}
			}
			if len(set.reps) > 0 {
				sp.sets = append(sp.sets, set)
			}
		}
		if len(sp.sets) > 0 {
			sp.channelConfigurations = servesChannelConfigurations(sp.sets)
			out = append(out, sp)
		}
	}
	return out
}

// servesChannelConfigurations decides whether a period's
// AudioChannelConfiguration elements are written: only when the period lists
// an audio Representation and every one it lists has a configuration, its own
// or its AdaptationSet's. A player may leave the tracks without a channel
// count out of its default choice, so a period where only some state one is
// written with none. This looks at presence, not at whether a player
// understands the scheme. An AdaptationSet is audio when the parser
// classified it so (imdp.MediaAudio), as buildAdaptationSet's contentType
// does.
func servesChannelConfigurations(sets []outlineSet) bool {
	audio := false
	for _, set := range sets {
		if set.as.MediaType != imdp.MediaAudio {
			continue
		}
		for _, rep := range set.reps {
			if len(set.as.ChannelConfigurations) == 0 && len(rep.ChannelConfigurations) == 0 {
				return false
			}
			audio = true
		}
	}
	return audio
}

// repServed reports whether a manifest over run lists origRep: it does when
// run lists published segments of it, and otherwise announces it from the
// origin's SegmentTemplate, unless run cuts its period. A cut period announces
// nothing that way: it would number segments the gateway never stored under
// the numbers it did. The other addressing schemes name no segment the
// gateway could serve, so such a Representation waits for one to be stored.
func repServed(orig *imdp.ParsedMPD, origRep *imdp.ParsedRepresentation, origAS *imdp.ParsedAdaptationSet,
	origPeriod *imdp.ParsedPeriod, run servedRun) bool {
	if published := run.lists[repKey{origPeriod.ID, origAS.ID, origRep.ID}].segs; len(published) > 0 && published[0].Timescale > 0 {
		return true
	}
	return !run.cut[origPeriod.ID] && orig.Addressing("", origPeriod, origAS, origRep).Scheme() == imdp.SchemeTemplate
}

func buildAdaptationSet(
	orig *imdp.ParsedMPD,
	set outlineSet,
	origPeriod *imdp.ParsedPeriod,
	channelConfigurations bool,
	run servedRun,
	cfg GeneratorConfig,
	slots *passthrough,
) (*gompeg.AdaptationSet, error) {
	origAS := set.as
	as := &gompeg.AdaptationSet{
		MimeType: adaptationSetMimeType(origAS),
		Role:     origAS.Roles,
	}
	if origAS.MediaType != imdp.MediaUnknown && origAS.MediaType != "" {
		ct := string(origAS.MediaType)
		as.ContentType = &ct
	}
	if origAS.Lang != "" {
		as.Lang = &origAS.Lang
	}

	for _, origRep := range set.reps {
		rep, segTmpl, err := buildRepresentation(orig, origRep, origAS, origPeriod, run, cfg)
		if err != nil {
			return nil, err
		}
		// Attach SegmentTemplate at rep level
		rep.SegmentTemplate = segTmpl
		var repConfigurations []imdp.ChannelConfiguration
		if channelConfigurations {
			repConfigurations = origRep.ChannelConfigurations
		}
		rep.ContentProtections = append(slots.channelConfigurations(repConfigurations),
			slots.contentProtections(origRep.ParsedContentProtections)...)
		as.Representations = append(as.Representations, *rep)
	}

	as.ContentProtections = slots.contentProtections(origAS.ParsedContentProtections)
	// go-mpd has no Accessibility, Label or AudioChannelConfiguration
	// element: their slots sit in the Role list, ahead of the source Roles,
	// the configurations first, then the Labels, then Accessibility, which is
	// where the schema puts them.
	as.Role = append(append(slots.setPreamble(origAS, channelConfigurations), slots.accessibility(origAS.Accessibility)...), as.Role...)
	return as, nil
}

func buildRepresentation(
	orig *imdp.ParsedMPD,
	origRep *imdp.ParsedRepresentation,
	origAS *imdp.ParsedAdaptationSet,
	origPeriod *imdp.ParsedPeriod,
	run servedRun,
	cfg GeneratorConfig,
) (*gompeg.Representation, *gompeg.SegmentTemplate, error) {
	rep := &gompeg.Representation{
		ID:        &origRep.ID,
		Bandwidth: &origRep.Bandwidth,
	}
	if origRep.Width > 0 {
		rep.Width = &origRep.Width
	}
	if origRep.Height > 0 {
		rep.Height = &origRep.Height
	}
	if origRep.Codecs != "" {
		rep.Codecs = &origRep.Codecs
	}

	// Everything read from the snapshot describes one instant, so the whole
	// manifest does and the processor cannot move underneath it. Key by
	// origAS.ID (positional index) to support multiple ASes of the same
	// MediaType.
	//
	// Not gated on GatewayBaseURL: an empty base is the documented default
	// (relative URLs, resolved against the manifest's own URL), and skipping
	// the timeline there emitted a representation carrying no segment info,
	// which players reject outright.
	list := run.lists[repKey{origPeriod.ID, origAS.ID, origRep.ID}]
	published := list.segs
	if len(published) > 0 && published[0].Timescale > 0 {
		return rep, timelineTemplate(cfg, origPeriod.ID, origAS.ID, origRep.ID, published, list.anchorPTS), nil
	}

	// Nothing published yet: repServed admitted it only for an origin
	// SegmentTemplate to announce it from.
	timing := orig.Addressing("", origPeriod, origAS, origRep).Timing()
	mediaPath, initPath := templatePaths(cfg, origPeriod.ID, origAS.ID, origRep.ID)
	st := &gompeg.SegmentTemplate{
		Media:          &mediaPath,
		Initialization: &initPath,
	}
	if timing.Timescale > 0 {
		st.Timescale = &timing.Timescale
	}
	if timing.Duration > 0 {
		st.Duration = &timing.Duration
		st.StartNumber = &timing.StartNumber
	}
	// Pass through presentationTimeOffset so the player can correctly map segment
	// numbers to wall-clock time (required for live streams with large startNumbers).
	if timing.PresentationTimeOffset > 0 {
		pto := timing.PresentationTimeOffset
		st.PresentationTimeOffset = &pto
	}
	return rep, st, nil
}

// timelineTemplate is the SegmentTemplate of a representation with published
// segments to list, whatever scheme the origin used: the gateway's own paths and a
// SegmentTimeline of what is stored, in the timescale ingest recorded for it.
func timelineTemplate(cfg GeneratorConfig, periodID, asID, repID string, published []index.SegmentState, anchorPTS int64) *gompeg.SegmentTemplate {
	mediaPath, initPath := templatePaths(cfg, periodID, asID, repID)
	timescale := uint64(published[0].Timescale)
	startNo := published[0].SegNo
	st := &gompeg.SegmentTemplate{
		Media:           &mediaPath,
		Initialization:  &initPath,
		Timescale:       &timescale,
		StartNumber:     &startNo,
		SegmentTimeline: buildTimeline(published),
	}
	// Align PresentationTimeOffset with the actual media StartPTS so that
	// players compute (T - PTO) / timescale = seconds from window start, not
	// seconds since epoch (which would show seekbar as "N years"). It is the
	// start of the first segment before any cut (servedList.anchorPTS).
	if anchorPTS > 0 {
		pto := uint64(anchorPTS)
		st.PresentationTimeOffset = &pto
	}
	return st
}

// templatePaths are the SegmentTemplate media and initialization attributes
// of a period's representation.
func templatePaths(cfg GeneratorConfig, periodID, asID, repID string) (media, init string) {
	media = gwurl.SegmentTemplatePath(cfg.ChannelID, periodID, repID)
	init = gwurl.InitTemplatePath(cfg.ChannelID, periodID, repID)
	if cfg.URLVersion != nil {
		v := cfg.URLVersion(periodID, asID, repID)
		media, init = gwurl.Versioned(media, v), gwurl.Versioned(init, v)
	}
	return media, init
}

// buildTimeline converts a list of published SegmentState entries to a SegmentTimeline,
// collapsing consecutive equal-duration entries with the r (repeat) attribute.
func buildTimeline(segs []index.SegmentState) *gompeg.SegmentTimeline {
	if len(segs) == 0 {
		return nil
	}
	timeline := &gompeg.SegmentTimeline{}
	var cur *gompeg.SegmentTimelineS

	for _, seg := range segs {
		dur := uint64(seg.EndPTS - seg.StartPTS)
		pts := uint64(seg.StartPTS)

		if cur == nil {
			cur = &gompeg.SegmentTimelineS{T: &pts, D: dur}
		} else if cur.D == dur && nextTimelinePTS(cur) == pts {
			// Extend the repeat count
			if cur.R == nil {
				r := int64(1)
				cur.R = &r
			} else {
				*cur.R++
			}
		} else {
			timeline.S = append(timeline.S, cur)
			cur = &gompeg.SegmentTimelineS{T: &pts, D: dur}
		}
	}
	if cur != nil {
		timeline.S = append(timeline.S, cur)
	}
	return timeline
}

func dynamicMinimumUpdatePeriod(orig, fallback time.Duration) time.Duration {
	if orig > 0 {
		return orig
	}
	if fallback > 0 {
		return fallback
	}
	return 2 * time.Second
}

func projectPublishedSegments(segs []index.SegmentState, cfg GeneratorConfig) []index.SegmentState {
	if len(segs) == 0 {
		return nil
	}

	liveEdge := segs[len(segs)-1].EndSec()
	for _, seg := range segs {
		if end := seg.EndSec(); end > liveEdge {
			liveEdge = end
		}
	}

	safeEdge := cfg.Window.SafeEdgeSec(liveEdge)
	if safeEdge <= 0 {
		return segs
	}

	windowStart := -1.0
	if cfg.Window.Depth > 0 {
		windowStart = cfg.Window.StartSec(liveEdge)
	}

	out := make([]index.SegmentState, 0, len(segs))
	for _, seg := range segs {
		end := seg.EndSec()
		if end > safeEdge {
			continue
		}
		if windowStart >= 0 && end <= windowStart {
			continue
		}
		out = append(out, seg)
	}
	if len(out) == 0 {
		return segs
	}
	return out
}

// servesContentProtection reports whether a manifest generated under cfg
// writes cp: every served manifest, and SignalledDRM, decide it here.
func servesContentProtection(cp imdp.ParsedContentProtection, cfg GeneratorConfig) bool {
	return cp.SchemeIDURI != "" && contentProtectionAllowed(cp.SchemeIDURI, cfg)
}

// SignalledDRM reports which of PlayReady and Widevine the manifest Generate
// writes from p, snap and cfg signals: a system is signalled by its own
// ContentProtection or by the common mp4protection one, which both systems
// key on, as long as cfg leaves that system on. It decides what is written
// as Generate does (serveRun, servedOutline, servesContentProtection) without
// rendering anything. A nil p signals neither.
func SignalledDRM(p *imdp.ParsedMPD, snap index.Snapshot, cfg GeneratorConfig) (playReady, widevine bool) {
	if p == nil {
		return false, false
	}
	mark := func(cps []imdp.ParsedContentProtection) {
		for _, cp := range cps {
			if !servesContentProtection(cp, cfg) {
				continue
			}
			switch imdp.ClassifyScheme(cp.SchemeIDURI) {
			case imdp.ContentProtectionPlayReady:
				playReady = true
			case imdp.ContentProtectionWidevine:
				widevine = true
			case imdp.ContentProtectionCENC:
				playReady = playReady || !cfg.DisablePlayReady
				widevine = widevine || !cfg.DisableWidevine
			}
		}
	}
	for _, period := range servedOutline(p, serveRun(p, snap, cfg)) {
		for _, set := range period.sets {
			mark(set.as.ParsedContentProtections)
			for _, rep := range set.reps {
				mark(rep.ParsedContentProtections)
			}
		}
	}
	return playReady, widevine
}

func contentProtectionAllowed(schemeIDURI string, cfg GeneratorConfig) bool {
	switch imdp.ClassifyScheme(schemeIDURI) {
	case imdp.ContentProtectionPlayReady:
		return !cfg.DisablePlayReady
	case imdp.ContentProtectionWidevine:
		return !cfg.DisableWidevine
	case imdp.ContentProtectionCENC:
		// The common cenc element carries the default_KID both systems key on,
		// so it survives while either system is still enabled. This is an OR on
		// purpose: making it an AND drops the element as soon as one system is
		// disabled, and every remaining encrypted stream stops decrypting.
		return !cfg.DisablePlayReady || !cfg.DisableWidevine
	default:
		// An unrecognised system (FairPlay, say) is passed through untouched
		// rather than silently dropped.
		return true
	}
}

func nextTimelinePTS(s *gompeg.SegmentTimelineS) uint64 {
	if s == nil || s.T == nil {
		return 0
	}
	repeats := uint64(1)
	if s.R != nil && *s.R > 0 {
		repeats += uint64(*s.R)
	}
	return *s.T + repeats*s.D
}

// accessibilityElement spells a as an Accessibility element, attributes
// escaped as encoding/xml escapes them.
func accessibilityElement(a imdp.Accessibility) string {
	return descriptorElement("Accessibility", a.ID, a.SchemeIDURI, a.Value)
}

// channelConfigurationElements spells ccs as AudioChannelConfiguration
// elements.
func channelConfigurationElements(ccs []imdp.ChannelConfiguration) []string {
	var out []string
	for _, c := range ccs {
		out = append(out, descriptorElement("AudioChannelConfiguration", c.ID, c.SchemeIDURI, c.Value))
	}
	return out
}

// labelElements spells ls as Label elements, in order.
func labelElements(ls []imdp.Label) []string {
	var out []string
	for _, l := range ls {
		out = append(out, labelElement(l))
	}
	return out
}

// labelElement spells l as a Label element, its text and attributes escaped
// as encoding/xml escapes them.
func labelElement(l imdp.Label) string {
	var b strings.Builder
	b.WriteString(`<Label`)
	for _, attr := range []struct{ name, val string }{{"id", l.ID}, {"lang", l.Lang}} {
		if attr.val == "" {
			continue
		}
		b.WriteString(` ` + attr.name + `="`)
		_ = xml.EscapeText(&b, []byte(attr.val))
		b.WriteString(`"`)
	}
	b.WriteString(`>`)
	_ = xml.EscapeText(&b, []byte(l.Text))
	b.WriteString(`</Label>`)
	return b.String()
}

// descriptorElement spells a descriptor element named name with the given
// id, schemeIdUri and value attributes, those that are empty left out.
func descriptorElement(name, id, schemeIDURI, value string) string {
	var b strings.Builder
	b.WriteString(`<` + name)
	for _, attr := range []struct{ name, val string }{{"id", id}, {"schemeIdUri", schemeIDURI}, {"value", value}} {
		if attr.val == "" {
			continue
		}
		b.WriteString(` ` + attr.name + `="`)
		_ = xml.EscapeText(&b, []byte(attr.val))
		b.WriteString(`"`)
	}
	b.WriteString(`/>`)
	return b.String()
}

// rewriteProElements rewrites the LA_URL inside every PlayReady pro element
// in one ContentProtection element, however the source prefixed it. The rest
// of the element's bytes, whitespace around the blob included, are kept.
func rewriteProElements(raw, licenseURL string) string {
	// The wrapper binds mspr the way the output root does, so a pro element
	// that relies on the root's declaration still resolves to its namespace.
	const open = `<w xmlns:mspr="` + imdp.NamespaceMSPR + `">`
	doc := open + raw + `</w>`

	type span struct{ start, end int }
	var blobs []span
	dec := xml.NewDecoder(strings.NewReader(doc))
	dec.Strict = false
	inPro, depth, blobStart := false, 0, 0
	for {
		before := int(dec.InputOffset())
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if inPro {
				depth++
			} else if t.Name.Local == "pro" && t.Name.Space == imdp.NamespaceMSPR {
				inPro, depth, blobStart = true, 1, int(dec.InputOffset())
			}
		case xml.EndElement:
			if inPro {
				if depth--; depth == 0 {
					inPro = false
					blobs = append(blobs, span{blobStart, before})
				}
			}
		}
	}

	var b bytes.Buffer
	last := 0
	for _, sp := range blobs {
		text := doc[sp.start:sp.end]
		b64 := strings.TrimSpace(text)
		rewritten, err := RewriteLAURL(b64, licenseURL)
		if err != nil || b64 == "" {
			continue // keep original on error
		}
		lead := strings.Index(text, b64)
		b.WriteString(doc[last : sp.start+lead])
		b.WriteString(rewritten)
		last = sp.start + lead + len(b64)
	}
	b.WriteString(doc[last:])
	out := b.String()
	return out[len(open) : len(out)-len(`</w>`)]
}

// injectNamespaces adds xmlns:cenc and xmlns:mspr declarations to the MPD
// root element so that prefixed child elements are valid XML.
func injectNamespaces(b []byte) []byte {
	const marker = `<MPD `
	const inject = `xmlns:cenc="` + imdp.NamespaceCENC + `" xmlns:mspr="` + imdp.NamespaceMSPR + `" `
	s := string(b)
	if idx := strings.Index(s, marker); idx >= 0 {
		s = s[:idx+len(marker)] + inject + s[idx+len(marker):]
	}
	return []byte(s)
}

// vodPeriodLayout returns where each period of a multi-period VOD starts,
// and where the last one ends.
//
// A VOD's periods can come from MPDs the origin served at different times
// (ADR-0008), and a period an origin restart started usually carries the same
// start as the one it ended. Each period therefore starts at the start its
// origin gave it, or where the period before it ends if that is later, and
// lasts as long as the segments it lists span (periodSpan). A period the run
// drops (servedRun) is left out, so that it does not stretch what follows.
// With fewer than two periods it returns nil: one period keeps its origin
// start, and vodDuration already measures it.
func vodPeriodLayout(orig *imdp.ParsedMPD, run servedRun) (map[string]time.Duration, time.Duration) {
	if len(orig.Periods) < 2 {
		return nil, 0
	}
	starts := make(map[string]time.Duration, len(orig.Periods))
	var end time.Duration
	for _, p := range orig.Periods {
		if run.dropped[p.ID] {
			continue
		}
		start := max(p.Start, end)
		starts[p.ID] = start
		end = start + periodSpan(run, p.ID)
	}
	return starts, end
}

// periodSpan is how long the segments the run lists of period periodID last,
// measured as vodDuration measures a whole channel.
func periodSpan(run servedRun, periodID string) time.Duration {
	return segmentSpan(func(fn func(index.RepRef, []index.SegmentState)) {
		run.forEachRep(func(ref index.RepRef, published []index.SegmentState) {
			if ref.PeriodID == periodID {
				fn(ref, published)
			}
		})
	})
}

// vodEnd is where a VOD manifest's presentation ends, which is its
// mediaPresentationDuration: where the last period ends when the periods are
// laid out one after another (vodPeriodLayout), else what the listed segments
// span (vodDuration), else finalDuration, the origin's own, as a last resort.
func vodEnd(orig *imdp.ParsedMPD, run servedRun, finalDuration time.Duration) time.Duration {
	if _, end := vodPeriodLayout(orig, run); end > 0 {
		return end
	}
	if d := vodDuration(orig, run); d > 0 {
		return d
	}
	return finalDuration
}

// VODCut says that the DASH manifest of a VOD ends where a hole in its stored
// audio or video cuts it.
type VODCut struct {
	// PeriodID is the period the manifest is cut in; none after it is listed.
	PeriodID string
	// End is where the manifest ends: its mediaPresentationDuration.
	End time.Duration
}

// ServedVODCut reports whether the VOD manifest Generate would build from
// orig, snap and cfg is shortened by a hole in the segment numbers of timed
// audio or video (see serveRun), and where it ends. cfg.Mode must be ModeVOD.
// A hole in text, or in a Representation that says nothing of time, does not
// cut the manifest and is not reported. It is the same decision and the same
// end Generate uses.
func ServedVODCut(orig *imdp.ParsedMPD, snap index.Snapshot, cfg GeneratorConfig) (VODCut, bool) {
	if cfg.Mode != ModeVOD {
		return VODCut{}, false
	}
	run := serveRun(orig, snap, cfg)
	for _, p := range orig.Periods {
		if run.cut[p.ID] {
			return VODCut{PeriodID: p.ID, End: vodEnd(orig, run, cfg.FinalDuration)}, true
		}
	}
	return VODCut{}, false
}

// vodDuration computes total content duration from the channel index by
// calculating (maxEndPTS - minStartPTS) / timescale per timescale group and
// returning the longest span. This correctly handles live streams where PTS
// values are large absolute timestamps — using maxEndPTS alone would yield
// decades; the span gives the actual recording length.
func vodDuration(orig *imdp.ParsedMPD, run servedRun) time.Duration {
	if d := segmentSpan(run.forEachRep); d > 0 {
		return d
	}
	return orig.MediaPresentationDuration
}

// segmentSpan is the longest span, per timescale, from the earliest start to
// the latest end of the segments forEach visits, or 0 if none has timing.
func segmentSpan(forEach func(func(index.RepRef, []index.SegmentState))) time.Duration {
	type span struct {
		start, end int64
		set        bool
	}
	spans := make(map[uint32]*span)

	forEach(func(_ index.RepRef, published []index.SegmentState) {
		for _, seg := range published {
			if seg.Timescale == 0 || seg.EndPTS == 0 {
				continue
			}
			sp := spans[seg.Timescale]
			if sp == nil {
				spans[seg.Timescale] = &span{start: seg.StartPTS, end: seg.EndPTS, set: true}
				continue
			}
			if seg.StartPTS < sp.start {
				sp.start = seg.StartPTS
			}
			if seg.EndPTS > sp.end {
				sp.end = seg.EndPTS
			}
		}
	})

	var maxDurSec float64
	for ts, sp := range spans {
		if sp.set && sp.end > sp.start {
			if d := float64(sp.end-sp.start) / float64(ts); d > maxDurSec {
				maxDurSec = d
			}
		}
	}
	return time.Duration(maxDurSec * float64(time.Second))
}

// xsdDurationPtr converts a time.Duration to a *xsd.Duration.
func xsdDurationPtr(d time.Duration) *xsd.Duration {
	secs := int64(d.Seconds())
	ns := int64(d) - secs*int64(time.Second)
	return &xsd.Duration{Seconds: secs, Nanoseconds: ns}
}
