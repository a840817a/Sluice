package mpd

import (
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/a840817a/sluice/internal/validate"
)

// Scheme is how an MPD addresses one Representation's segments.
type Scheme uint8

const (
	// SchemeNone means the Representation has no addressing the gateway reads.
	SchemeNone Scheme = iota
	// SchemeTemplate is a SegmentTemplate, number-based or with a SegmentTimeline.
	SchemeTemplate
	// SchemeList is a SegmentList of explicit SegmentURLs.
	SchemeList
	// SchemeBase is a SegmentBase: one file whose sidx lists the segments.
	SchemeBase
)

// ByteRange is an inclusive range of bytes within a file. End == 0 means the
// whole file, as in queue.SegmentTask.RangeEnd.
type ByteRange struct{ Start, End uint64 }

// Location is where one init, index or segment is fetched from: URL, then
// each of Fallbacks in turn, every one of them read at Range.
type Location struct {
	URL       string
	Fallbacks []string
	Range     ByteRange
}

// Segment is one media segment an MPD lists for a Representation.
type Segment struct {
	Number, Time, Duration uint64
	Timescale              uint32
	Media                  Location
}

// Timing is the timing a Representation's addressing declares, with absent
// attributes inherited from its AdaptationSet.
type Timing struct {
	Timescale, PresentationTimeOffset, StartNumber, Duration uint64
}

// OffsetSeconds is PresentationTimeOffset in seconds.
func (t Timing) OffsetSeconds() float64 {
	return float64(t.PresentationTimeOffset) / float64(max(t.Timescale, 1))
}

// maxBaseURLs bounds how many alternative bases one BaseURL chain keeps.
// Every level multiplies the alternatives of the levels above it, and every
// one of them comes from the origin's manifest.
const maxBaseURLs = 8

// Addressing answers where one Representation's init, index and segments
// are: the MPD's addressing scheme for it, with every BaseURL from the
// manifest's own location down to the Representation resolved once.
type Addressing struct {
	p      *ParsedMPD
	period *ParsedPeriod
	rep    *ParsedRepresentation

	scheme Scheme
	tmpl   *ParsedSegmentTemplate
	list   *ParsedSegmentList
	base   *ParsedSegmentBase

	// bases are the Representation's bases, primary first.
	bases []*url.URL
	// declared reports that some level of the chain has a BaseURL.
	declared bool
}

// Addressing returns how rep, of AdaptationSet as in period, is addressed
// by an MPD fetched from mpdURL. The scheme is the effective SegmentTemplate
// if there is one, else the SegmentList, else the SegmentBase.
//
// A @timescale that no level declares is 1 (ISO/IEC 23009-1,
// SegmentBase@timescale). The parser keeps it 0, which is how a
// Representation's template knows to inherit its AdaptationSet's, so the
// default is applied here, on a copy, after that inheritance.
func (p *ParsedMPD) Addressing(mpdURL string, period *ParsedPeriod, as *ParsedAdaptationSet, rep *ParsedRepresentation) *Addressing {
	a := &Addressing{p: p, period: period, rep: rep}
	switch {
	case rep.effectiveTemplate(as) != nil:
		t := *rep.effectiveTemplate(as)
		t.Timescale = max(t.Timescale, 1)
		a.scheme, a.tmpl = SchemeTemplate, &t
	case rep.effectiveSegmentList(as) != nil:
		l := *rep.effectiveSegmentList(as)
		l.Timescale = max(l.Timescale, 1)
		a.scheme, a.list = SchemeList, &l
	case rep.effectiveSegmentBase(as) != nil:
		b := *rep.effectiveSegmentBase(as)
		b.Timescale = max(b.Timescale, 1)
		a.scheme, a.base = SchemeBase, &b
	}

	start, err := url.Parse(mpdURL)
	if err != nil {
		start = &url.URL{}
	}
	a.bases = []*url.URL{start}
	for _, level := range [][]string{
		baseURLList(p.BaseURL, p.AltBaseURLs),
		baseURLList(period.BaseURL, period.AltBaseURLs),
		baseURLList(as.BaseURL, as.AltBaseURLs),
		baseURLList(rep.BaseURL, rep.AltBaseURLs),
	} {
		if len(level) == 0 {
			continue
		}
		a.declared = true
		a.bases = resolveBases(a.bases, level)
	}
	return a
}

// baseURLList is one level's BaseURLs, primary first, or nil when the level
// declares none.
func baseURLList(primary string, alts []string) []string {
	if primary == "" {
		return nil
	}
	return append([]string{primary}, alts...)
}

// resolveBases resolves every ref against every base (RFC 3986), keeping
// the first occurrence of each URL, at most maxBaseURLs. A ref that does not
// parse is skipped; if none does, the bases are kept as they were.
func resolveBases(bases []*url.URL, refs []string) []*url.URL {
	var out []*url.URL
	seen := make(map[string]bool)
	for _, b := range bases {
		for _, r := range refs {
			ref, err := url.Parse(r)
			if err != nil {
				continue
			}
			u := b.ResolveReference(ref)
			if s := u.String(); !seen[s] && len(out) < maxBaseURLs {
				seen[s] = true
				out = append(out, u)
			}
		}
	}
	if len(out) == 0 {
		return bases
	}
	return out
}

// locate resolves ref against the bases. An empty ref is the base itself:
// the file of a SegmentBase, or of a range with no URL of its own.
func (a *Addressing) locate(ref string, r ByteRange) Location {
	leaf := func(b *url.URL) string { return b.String() }
	if ref != "" {
		parsed, err := url.Parse(ref)
		if err != nil {
			return Location{URL: ref, Range: r}
		}
		leaf = func(b *url.URL) string { return b.ResolveReference(parsed).String() }
	}
	loc := Location{URL: leaf(a.bases[0]), Range: r}
	for _, b := range a.bases[1:] {
		if u := leaf(b); u != loc.URL {
			loc.Fallbacks = append(loc.Fallbacks, u)
		}
	}
	return loc
}

// Scheme is how the Representation is addressed.
func (a *Addressing) Scheme() Scheme { return a.scheme }

// Timing is the timing the Representation's addressing declares. A
// SegmentBase numbers its segments from 1 (IndexedSegments).
func (a *Addressing) Timing() Timing {
	switch a.scheme {
	case SchemeTemplate:
		return Timing{a.tmpl.Timescale, a.tmpl.PresentationTimeOffset, a.tmpl.StartNumber, a.tmpl.Duration}
	case SchemeList:
		return Timing{a.list.Timescale, a.list.PresentationTimeOffset, a.list.StartNumber, a.list.Duration}
	case SchemeBase:
		return Timing{Timescale: uint64(a.base.Timescale), PresentationTimeOffset: a.base.PresentationTimeOffset, StartNumber: 1}
	}
	return Timing{}
}

// Init locates the Representation's init. A SegmentBase's init may come back
// with a zero Range: the MPD did not say where it ends, and the caller has
// to find out. Init reports false when the MPD names no init, or for a
// SegmentBase when no level of the chain declares a BaseURL.
func (a *Addressing) Init() (Location, bool) {
	switch a.scheme {
	case SchemeTemplate:
		if a.tmpl.Init == "" {
			return Location{}, false
		}
		return a.locate(a.tmpl.initURL(a.rep.ID), ByteRange{}), true
	case SchemeList:
		if a.list.InitURL == "" && a.list.InitRange == "" {
			return Location{}, false
		}
		return a.locate(a.list.InitURL, rangeOf(a.list.InitRange)), true
	case SchemeBase:
		if !a.declared {
			return Location{}, false
		}
		return a.locate("", rangeOf(a.base.InitRange)), true
	}
	return Location{}, false
}

// Index locates a SegmentBase's sidx. It reports false for any other scheme,
// for an indexRange that does not parse, and when no level of the chain
// declares a BaseURL.
func (a *Addressing) Index() (Location, bool) {
	if a.scheme != SchemeBase || !a.declared {
		return Location{}, false
	}
	start, end, ok := parseByteRange(a.base.IndexRange)
	if !ok {
		return Location{}, false
	}
	return a.locate("", ByteRange{start, end}), true
}

// IndexedSegments lists a SegmentBase's segments from sidx, the bytes Index
// locates, numbered from 1.
func (a *Addressing) IndexedSegments(sidx []byte) ([]Segment, error) {
	idx, ok := a.Index()
	if !ok {
		return nil, fmt.Errorf("representation %s has no index", a.rep.ID)
	}
	timescale, _, entries, err := validate.ParseSidxBytes(sidx, idx.Range.End+1)
	if err != nil {
		return nil, err
	}
	file := a.locate("", ByteRange{})
	segs := make([]Segment, 0, len(entries))
	for i, e := range entries {
		media := file
		media.Range = ByteRange{e.Offset, e.Offset + e.Size - 1}
		segs = append(segs, Segment{
			Number:    uint64(i + 1),
			Duration:  uint64(e.Duration),
			Timescale: timescale,
			Media:     media,
		})
	}
	return segs, nil
}

// Segments lists the segments a SegmentTemplate or SegmentList names at now,
// which places a dynamic MPD's live window. The second result reports that
// the list was cut at maxSegmentsPerPass, so its length is a floor. A
// SegmentBase lists its segments in its index instead (IndexedSegments).
func (a *Addressing) Segments(now time.Time) ([]Segment, bool) {
	switch a.scheme {
	case SchemeTemplate:
		refs, truncated := segmentNumbers(a.p, a.period, a.tmpl, now)
		segs := make([]Segment, 0, len(refs))
		for _, r := range refs {
			d := a.tmpl.Duration
			if d == 0 {
				d = r.dur
			}
			segs = append(segs, Segment{
				Number:    r.segNo,
				Time:      r.segTime,
				Duration:  d,
				Timescale: uint32(a.tmpl.Timescale),
				Media:     a.locate(a.tmpl.segmentURL(r.segNo, r.segTime, a.rep.ID), ByteRange{}),
			})
		}
		return segs, truncated
	case SchemeList:
		segs := make([]Segment, 0, len(a.list.Segments))
		for i, s := range a.list.Segments {
			segs = append(segs, Segment{
				Number:    a.list.StartNumber + uint64(i),
				Duration:  a.list.Duration,
				Timescale: uint32(a.list.Timescale),
				Media:     a.locate(s.URL, rangeOf(s.MediaRange)),
			})
		}
		return segs, false
	}
	return nil, false
}

// SegmentLocation locates one segment without listing the others, by what
// Segments or IndexedSegments named it: its number, its MPD time, which
// $Time$ addressing needs, and its byte range, which only a SegmentBase's
// index says. It reports false when the addressing cannot locate it: a
// number outside a SegmentList, or a SegmentBase segment with no range or
// no BaseURL.
func (a *Addressing) SegmentLocation(number, time uint64, r ByteRange) (Location, bool) {
	switch a.scheme {
	case SchemeTemplate:
		return a.locate(a.tmpl.segmentURL(number, time, a.rep.ID), ByteRange{}), true
	case SchemeList:
		if number < a.list.StartNumber || number-a.list.StartNumber >= uint64(len(a.list.Segments)) {
			return Location{}, false
		}
		s := a.list.Segments[number-a.list.StartNumber]
		return a.locate(s.URL, rangeOf(s.MediaRange)), true
	case SchemeBase:
		if !a.declared || r == (ByteRange{}) {
			return Location{}, false
		}
		return a.locate("", r), true
	}
	return Location{}, false
}

// HighestListed is the highest segment number the MPD lists at now, for the
// schemes whose segments the MPD itself numbers.
func (a *Addressing) HighestListed(now time.Time) (uint64, bool) {
	switch a.scheme {
	case SchemeTemplate:
		segs, _ := a.Segments(now)
		if len(segs) == 0 {
			return 0, false
		}
		top := segs[0].Number
		for _, s := range segs[1:] {
			top = max(top, s.Number)
		}
		return top, true
	case SchemeList:
		if len(a.list.Segments) == 0 {
			return 0, false
		}
		return a.list.StartNumber + uint64(len(a.list.Segments)) - 1, true
	}
	return 0, false
}

// rangeOf parses s as a byte range; one that does not parse is the whole file.
func rangeOf(s string) ByteRange {
	start, end, ok := parseByteRange(s)
	if !ok {
		return ByteRange{}
	}
	return ByteRange{start, end}
}

// maxSegmentsPerPass bounds how many segments one discovery pass may derive for
// a single representation. Every input to that count — timeShiftBufferDepth,
// period duration, SegmentTimeline @r — comes from the origin's manifest, so a
// malformed or hostile one can otherwise ask for an allocation large enough to
// OOM the gateway and take every channel down with it. 100k segments is roughly
// two days of 2-second segments: far past any real DVR window or VOD asset,
// while still cheap to allocate.
const maxSegmentsPerPass = 100_000

// segRef pairs a segment number with its presentation start time (timescale units).
// segTime is non-zero only for SegmentTimeline-based templates ($Time$ addressing);
// number-based templates leave it at 0.
// dur is the per-S element duration (SegmentTimeline d attribute); 0 for number-based templates.
type segRef struct {
	segNo   uint64
	segTime uint64
	dur     uint64
}

// segmentNumbers enumerates one representation's segments. The second result
// reports that the enumeration hit maxSegmentsPerPass and is therefore a floor
// rather than the true count — which matters to the caller, because a progress
// total derived from a floor must not be used to compute a percentage or an ETA.
func segmentNumbers(p *ParsedMPD, period *ParsedPeriod, tmpl *ParsedSegmentTemplate, now time.Time) ([]segRef, bool) {
	if len(tmpl.Timeline) > 0 {
		return segmentNumbersFromTimeline(p, period, tmpl, now)
	}
	return segmentNumbersFromDuration(p, period, tmpl, now)
}

func segmentNumbersFromDuration(p *ParsedMPD, period *ParsedPeriod, tmpl *ParsedSegmentTemplate, now time.Time) ([]segRef, bool) {
	start := tmpl.StartNumber
	var end uint64

	if p.Type == PresentationStatic {
		// Static: all segments from start to last.
		last := tmpl.lastSegmentNumber(p.periodDuration(period))
		if last == 0 || last < start {
			return nil, false
		}
		end = last
	} else {
		// Dynamic: compute live window from wall clock.
		// Do NOT guard on Duration here: liveWindow handles d==0 itself.
		left, count := liveWindow(p, period, tmpl.Duration, tmpl.Timescale, now)
		if count == 0 {
			return nil, false
		}
		start += left
		end = start + count - 1
	}

	truncated := false
	if end-start >= maxSegmentsPerPass {
		slog.Warn("origin segment range truncated",
			"start", start, "end", end, "cap", maxSegmentsPerPass)
		// A static MPD is fetched from its start; a live window keeps its
		// live edge (keepsNewest).
		if keepsNewest(p) {
			start = end - maxSegmentsPerPass + 1
		} else {
			end = start + maxSegmentsPerPass - 1
		}
		truncated = true
	}

	refs := make([]segRef, 0, end-start+1)
	for n := start; n <= end; n++ {
		refs = append(refs, segRef{segNo: n})
	}
	return refs, truncated
}

// periodDuration is how long period lasts: its @duration, or when it
// declares none, the gap to the next Period's start, or for the last Period
// what remains of mediaPresentationDuration (ISO/IEC 23009-1 5.3.2.1). It is
// 0 when none of these is known.
func (p *ParsedMPD) periodDuration(period *ParsedPeriod) time.Duration {
	if period.Duration > 0 {
		return period.Duration
	}
	for i, pp := range p.Periods {
		if pp != period {
			continue
		}
		if i+1 < len(p.Periods) {
			if next := p.Periods[i+1].Start; next > period.Start {
				return next - period.Start
			}
			return 0
		}
		if p.MediaPresentationDuration > period.Start {
			return p.MediaPresentationDuration - period.Start
		}
	}
	return 0
}

// keepsNewest reports that a list of p's segments cut at maxSegmentsPerPass
// keeps its newest segments. Discovery lists the same cut on every pass and
// drops what it has enqueued, so a live window cut to its oldest segments
// would leave the gateway behind the live edge by the rest of the window for
// as long as the stream runs. A static MPD is fetched from its start, and
// the next pass after a cut lists the same segments again.
func keepsNewest(p *ParsedMPD) bool { return p.Type == PresentationDynamic }

// timelineRun is n segments of one S element: numbered from segNo, the first
// at media time t, each of duration d.
type timelineRun struct{ segNo, t, d, n uint64 }

// trimBefore drops from runs the segments whose media time is before
// earliest.
func trimBefore(runs []timelineRun, earliest uint64) []timelineRun {
	out := runs[:0]
	for _, r := range runs {
		if r.t < earliest {
			if r.d == 0 {
				continue
			}
			k := (earliest - r.t + r.d - 1) / r.d
			if k >= r.n {
				continue
			}
			r.segNo, r.t, r.n = r.segNo+k, r.t+k*r.d, r.n-k
		}
		out = append(out, r)
	}
	return out
}

func segmentNumbersFromTimeline(p *ParsedMPD, period *ParsedPeriod, tmpl *ParsedSegmentTemplate, now time.Time) ([]segRef, bool) {
	// The S elements are first counted as runs, so that a cut list can keep
	// either end of them without listing what it drops.
	var runs []timelineRun
	segNo := tmpl.StartNumber
	curTime := uint64(0)

	for i, s := range tmpl.Timeline {
		if i == 0 || s.T != 0 {
			curTime = s.T
		}
		n := uint64(s.R) + 1
		if s.R < 0 {
			// An open-ended S repeats until the next S starts or, as the last
			// S, until the Period ends (ISO/IEC 23009-1 5.3.9.6), and in a
			// live MPD no further than the live edge.
			if s.D == 0 {
				break
			}
			inPeriod, endKnown := periodRunLength(p, period, tmpl, curTime, s.D)
			if i+1 < len(tmpl.Timeline) && tmpl.Timeline[i+1].T > curTime {
				n = (tmpl.Timeline[i+1].T - curTime + s.D - 1) / s.D
			} else if i+1 == len(tmpl.Timeline) && p.Type == PresentationDynamic && !p.AvailabilityStartTime.IsZero() {
				skip, live, earliest := openEndedLiveRun(p, period, tmpl, curTime, s.D, now)
				// Earlier S elements keep only what the window still holds.
				runs = trimBefore(runs, earliest)
				segNo += skip
				curTime += skip * s.D
				n = live
			} else if i+1 == len(tmpl.Timeline) && endKnown {
				n = inPeriod
			} else {
				_, n = liveWindow(p, period, s.D, tmpl.Timescale, now)
			}
		}
		if n > 0 {
			runs = append(runs, timelineRun{segNo: segNo, t: curTime, d: s.D, n: n})
		}
		segNo += n
		curTime += n * s.D
	}

	var total uint64
	for _, r := range runs {
		total += min(r.n, math.MaxUint64-total)
	}
	truncated := total > maxSegmentsPerPass
	var drop uint64
	if truncated {
		slog.Warn("origin SegmentTimeline truncated",
			"entries", len(tmpl.Timeline), "cap", maxSegmentsPerPass)
		if keepsNewest(p) {
			drop = total - maxSegmentsPerPass
		}
	}
	refs := make([]segRef, 0, min(total, maxSegmentsPerPass))
	for _, r := range runs {
		if drop >= r.n {
			drop -= r.n
			continue
		}
		for k := drop; k < r.n && uint64(len(refs)) < maxSegmentsPerPass; k++ {
			refs = append(refs, segRef{segNo: r.segNo + k, segTime: r.t + k*r.d, dur: r.d})
		}
		drop = 0
	}
	return refs, truncated
}

// openEndedLiveRun places the live window on the last S of a dynamic MPD's
// SegmentTimeline when that S repeats without end, starting at media time t
// with segments of duration d. As liveWindow does for a
// SegmentTemplate@duration, the window holds the newest windowSegments
// segments that have ended by the live edge: one still in progress is not
// yet available. skip is how many of the S's segments have aged out before
// the window, n how many are in it, and earliest the media time before
// which segments of earlier S elements are outside it.
func openEndedLiveRun(p *ParsedMPD, period *ParsedPeriod, tmpl *ParsedSegmentTemplate, t, d uint64, now time.Time) (skip, n, earliest uint64) {
	timescale := max(tmpl.Timescale, 1)
	elapsed := now.Sub(p.AvailabilityStartTime) - period.Start
	if elapsed < 0 {
		return 0, 0, 0
	}
	// The live edge in media time: its presentation time in the period plus
	// presentationTimeOffset.
	edge := ticks(elapsed, timescale) + tmpl.PresentationTimeOffset
	if edge < t {
		return 0, 0, 0
	}
	complete := (edge - t) / d
	window := windowSegments(p, d, timescale)
	if complete > window {
		skip = complete - window
		earliest = t + skip*d
	} else if back := (window - complete) * d; back < t {
		earliest = t - back
	}
	// Past the Period's end the S has no more segments, while the window
	// keeps sliding by the wall clock.
	n = complete
	if inPeriod, ok := periodRunLength(p, period, tmpl, t, d); ok {
		n = min(n, inPeriod)
	}
	n -= min(n, skip)
	return skip, n, earliest
}

// periodRunLength is how many segments of duration d, from media time t,
// start before period ends, and whether its end is known
// (periodDuration).
func periodRunLength(p *ParsedMPD, period *ParsedPeriod, tmpl *ParsedSegmentTemplate, t, d uint64) (uint64, bool) {
	dur := p.periodDuration(period)
	if dur <= 0 {
		return 0, false
	}
	end := ticks(dur, max(tmpl.Timescale, 1)) + tmpl.PresentationTimeOffset
	if end <= t {
		return 0, true
	}
	return (end - t + d - 1) / d, true
}

// windowSegments is how many segments of duration d the timeShiftBufferDepth
// window holds, 30 s worth when the MPD names no depth.
func windowSegments(p *ParsedMPD, d, timescale uint64) uint64 {
	return uint64(math.Ceil(p.WindowDepth().Seconds() / (float64(d) / float64(timescale))))
}

// WindowDepth is how far back the live window reaches: the
// timeShiftBufferDepth, 30 s when the MPD names none.
func (p *ParsedMPD) WindowDepth() time.Duration {
	if p.TimeShiftBufferDepth <= 0 {
		return 30 * time.Second
	}
	return p.TimeShiftBufferDepth
}

// liveWindow returns the live window at now for segments of duration d: left
// is how many of the period's segments have aged out of the
// timeShiftBufferDepth window before it, and count how many are inside it.
// A segment is available once it has ended (ISO/IEC 23009-1 5.3.9.5.3), so
// the window ends with the newest complete segment, not the one in progress.
// Without an availabilityStartTime there is no live edge to place, so left
// is 0.
//
// It deliberately takes no start number: availability is anchored on the period
// rather than on segment numbering — see the comment on elapsed below.
func liveWindow(p *ParsedMPD, period *ParsedPeriod, d, timescale uint64, now time.Time) (left, count uint64) {
	if d == 0 {
		return 0, 0
	}
	// Guard: treat missing timescale as 1 (DASH spec default).
	timescale = max(timescale, 1)
	windowSegs := windowSegments(p, d, timescale)
	if p.AvailabilityStartTime.IsZero() {
		return 0, windowSegs
	}

	// elapsed is how far the live edge is into the period. For a
	// duration-based SegmentTemplate the presentation time of the period's
	// first segment is 0, so it became available at AST + period.start,
	// regardless of the actual startNumber value — do NOT add
	// (startNumber-1)*d, which wrongly assumes startNumber is sequential
	// from 1.
	elapsed := now.Sub(p.AvailabilityStartTime) - period.Start
	if elapsed <= 0 {
		return 0, 0
	}
	complete := ticks(elapsed, timescale) / d

	// The shift buffer window ends at the live edge and slides by the wall
	// clock, past the Period's end too, when the Period has no more
	// segments.
	if complete > windowSegs {
		left = complete - windowSegs
	}
	last := complete
	if dur := p.periodDuration(period); dur > 0 {
		last = min(last, (ticks(dur, timescale)+d-1)/d)
	}
	return left, last - min(last, left)
}

// ticks is the non-negative duration dur in units of timescale, to the
// nanosecond, so that both live paths place the live edge at the same
// instant.
func ticks(dur time.Duration, timescale uint64) uint64 {
	return uint64(dur/time.Second)*timescale +
		uint64(dur%time.Second)*timescale/uint64(time.Second)
}

// parseByteRange parses a "start-end" byte range string.
func parseByteRange(s string) (start, end uint64, ok bool) {
	idx := strings.Index(s, "-")
	if idx < 0 {
		return
	}
	var err error
	start, err = strconv.ParseUint(s[:idx], 10, 64)
	if err != nil {
		return
	}
	end, err = strconv.ParseUint(s[idx+1:], 10, 64)
	if err != nil {
		return
	}
	ok = true
	return
}
