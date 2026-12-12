// Package hlsout renders outbound HLS playlists from the channel index.
//
// It is the HLS counterpart of internal/manifest: given the segments this
// gateway currently holds, it produces the master and media playlists that
// point clients back at the gateway's own segment endpoints. It never touches
// segment bytes — HLS sources are served through untouched.
//
// It imports store and hlskey on purpose: taking segment file extensions from
// store and key ids from hlskey.KeyID, the same code that writes the files and
// serves the keys, is what keeps a playlist from advertising a segment URL or
// key id that the gateway would not answer.
package hlsout

import (
	"encoding/hex"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/a840817a/sluice/internal/gwurl"
	"github.com/a840817a/sluice/internal/hlsdesc"
	"github.com/a840817a/sluice/internal/hlskey"
	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/store"
)

// The track descriptions this package renders are defined in internal/hlsdesc,
// shared with the ingest side that discovers them.

// MasterOptions controls master playlist rendering.
type MasterOptions struct {
	GatewayBaseURL string
	ChannelID      string
	// IndependentSegments mirrors the origin's EXT-X-INDEPENDENT-SEGMENTS tag.
	IndependentSegments bool
	// Renditions are demuxed audio tracks, emitted as EXT-X-MEDIA and bound to
	// variants by their AudioGroup.
	Renditions []hlsdesc.Rendition
	// Subtitles are demuxed WebVTT tracks, emitted as EXT-X-MEDIA:TYPE=SUBTITLES.
	Subtitles []hlsdesc.Subtitle
}

// MediaOptions controls media playlist rendering.
type MediaOptions struct {
	GatewayBaseURL string
	ChannelID      string
	RepID          string

	// VOD renders a terminated, full-history playlist.
	VOD bool
	// WindowSegments caps a live playlist to the newest N segments. Zero means
	// no cap.
	WindowSegments int
	// TargetDuration is the value to advertise. Callers must source this from a
	// StickyTargetDuration so it never decreases between reloads.
	TargetDuration int
	// KeyProxyBase is the base URL of this gateway's key proxy, e.g.
	// "https://gw/v1/channels/ch1/key". Segments stored as ciphertext get an
	// EXT-X-KEY pointing under it. When empty no key is advertised at all —
	// publishing the key server's URL instead would hand clients a credential
	// the gateway was meant to broker.
	KeyProxyBase string
	// URLVersion is the version (gwurl.Versioned) of the representation's
	// segment and init URLs in a period. Nil versions none.
	URLVersion func(periodID, asID, repID string) uint64
}

// version is o's URL version for AdaptationSet asID of period periodID.
func (o MediaOptions) version(periodID, asID string) uint64 {
	if o.URLVersion == nil {
		return 0
	}
	return o.URLVersion(periodID, asID, o.RepID)
}

// playlistEntry is one segment as the playlist numbers it.
type playlistEntry struct {
	seg       index.SegmentState
	msn       int64 // media sequence number
	periodIdx int   // position of its period in the playlist's period list
}

// numberPeriods lays the periods' segments out on one media-sequence line.
//
// Within a period a segment keeps its own number, offset so that the period's
// lowest number ever follows the previous period's highest: a stream that
// continues its numbering across periods keeps its numbers, and one that
// rewound after an origin reset is numbered after what came before it
// instead of below it, which players would read as going backwards. Each
// period contributes its contiguous run (index.ContiguousRun) in the requested mode.
func numberPeriods(periods []index.TimelinePeriod, vod bool) []playlistEntry {
	var out []playlistEntry
	var offset int64
	var prevLast int64
	started := false
	for i, p := range periods {
		if started {
			offset = prevLast + 1 - int64(p.First)
		}
		for _, s := range index.ContiguousRun(p.Segments, vod) {
			out = append(out, playlistEntry{seg: s, msn: offset + int64(s.SegNo), periodIdx: i})
		}
		prevLast = offset + int64(p.Last)
		started = true
	}
	return out
}

// consecutiveRun keeps the longest run of consecutive media sequence numbers,
// anchored like index.ContiguousRun: at the oldest entry for VOD, the newest for
// live. Within a period index.ContiguousRun already guarantees this; across a
// boundary it holds unless a period is missing its first or last segment.
func consecutiveRun(entries []playlistEntry, vod bool) []playlistEntry {
	if len(entries) == 0 {
		return nil
	}
	if vod {
		end := 1
		for end < len(entries) && entries[end].msn == entries[end-1].msn+1 {
			end++
		}
		return entries[:end]
	}
	start := len(entries) - 1
	for start > 0 && entries[start].msn == entries[start-1].msn+1 {
		start--
	}
	return entries[start:]
}

// VODCut says that the VOD media playlist built from periods ends before
// the segments stored.
type VODCut struct {
	// PeriodID is the period of the last segment the playlist lists.
	PeriodID string
	// End is how long the segments the playlist lists last.
	End time.Duration
}

// ServedVODCut reports whether the VOD playlist Media renders from periods
// lists fewer segments than are stored, because a number is missing, and what
// it lists. It runs the numbering and the run Media runs. A playlist whose
// listed segments carry no time says nothing of where it ends, so it is not
// reported, as DASH does not report a Representation with no timing.
func ServedVODCut(periods []index.TimelinePeriod) (VODCut, bool) {
	stored := 0
	for _, p := range periods {
		seen := make(map[uint64]bool, len(p.Segments))
		for _, s := range p.Segments {
			seen[s.SegNo] = true
		}
		stored += len(seen)
	}
	run := consecutiveRun(numberPeriods(periods, true), true)
	if len(run) >= stored {
		return VODCut{}, false
	}
	var sec float64
	for _, e := range run {
		sec += segmentDuration(e.seg)
	}
	if sec <= 0 {
		return VODCut{}, false
	}
	cut := VODCut{End: time.Duration(sec * float64(time.Second))}
	if len(run) > 0 {
		cut.PeriodID = periods[run[len(run)-1].periodIdx].PeriodID
	}
	return cut, true
}

// Master renders the multivariant playlist. Every variant URI points at this
// gateway's media playlist endpoint.
func Master(variants []hlsdesc.Variant, o MasterOptions) []byte {
	return master(variants, o, func(repID string) string {
		return gwurl.MediaPlaylistURL(strings.TrimRight(o.GatewayBaseURL, "/"), o.ChannelID, repID)
	})
}

func master(variants []hlsdesc.Variant, o MasterOptions, mediaURI func(string) string) []byte {
	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	b.WriteString("#EXT-X-VERSION:3\n")
	if o.IndependentSegments {
		b.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")
	}

	// Demuxed audio tracks, each pointing at its gateway media playlist.
	for _, r := range o.Renditions {
		attrs := []string{
			"TYPE=AUDIO",
			fmt.Sprintf("GROUP-ID=%q", r.GroupID),
			audioName(r.Name),
		}
		if r.Language != "" {
			attrs = append(attrs, fmt.Sprintf("LANGUAGE=%q", r.Language))
		}
		if r.Channels != "" {
			attrs = append(attrs, fmt.Sprintf("CHANNELS=%q", r.Channels))
		}
		if r.Default {
			attrs = append(attrs, "DEFAULT=YES", "AUTOSELECT=YES")
		}
		attrs = append(attrs, fmt.Sprintf("URI=%q",
			mediaURI(r.RepID)))
		b.WriteString("#EXT-X-MEDIA:" + strings.Join(attrs, ",") + "\n")
	}

	// Demuxed subtitle tracks.
	for _, s := range o.Subtitles {
		attrs := []string{
			"TYPE=SUBTITLES",
			fmt.Sprintf("GROUP-ID=%q", s.GroupID),
			fmt.Sprintf("NAME=%q", s.Name),
		}
		if s.Language != "" {
			attrs = append(attrs, fmt.Sprintf("LANGUAGE=%q", s.Language))
		}
		if s.Default {
			attrs = append(attrs, "DEFAULT=YES", "AUTOSELECT=YES")
		}
		if s.Forced {
			attrs = append(attrs, "FORCED=YES")
		}
		attrs = append(attrs, fmt.Sprintf("URI=%q",
			mediaURI(s.RepID)))
		b.WriteString("#EXT-X-MEDIA:" + strings.Join(attrs, ",") + "\n")
	}

	for _, v := range variants {
		attrs := []string{fmt.Sprintf("BANDWIDTH=%d", v.Bandwidth)}
		if v.AverageBandwidth > 0 {
			attrs = append(attrs, fmt.Sprintf("AVERAGE-BANDWIDTH=%d", v.AverageBandwidth))
		}
		if v.Width > 0 && v.Height > 0 {
			attrs = append(attrs, fmt.Sprintf("RESOLUTION=%dx%d", v.Width, v.Height))
		}
		if v.FrameRate > 0 {
			attrs = append(attrs, fmt.Sprintf("FRAME-RATE=%.3f", v.FrameRate))
		}
		if v.Codecs != "" {
			attrs = append(attrs, fmt.Sprintf("CODECS=%q", v.Codecs))
		}
		if v.AudioGroup != "" {
			attrs = append(attrs, fmt.Sprintf("AUDIO=%q", v.AudioGroup))
		}
		if v.SubtitleGroup != "" {
			attrs = append(attrs, fmt.Sprintf("SUBTITLES=%q", v.SubtitleGroup))
		}
		b.WriteString("#EXT-X-STREAM-INF:" + strings.Join(attrs, ",") + "\n")
		b.WriteString(mediaURI(v.RepID) + "\n")
	}

	return []byte(b.String())
}

// Media renders a media playlist for one representation from the segments the
// gateway currently holds, period by period (ADR-0005).
//
// Only a run of consecutive media sequence numbers is ever emitted: a playlist
// that skips one desynchronises players. Which run is chosen depends on the
// mode — see index.ContiguousRun. Each period boundary inside the run is marked
// with EXT-X-DISCONTINUITY and a fresh EXT-X-MAP, as is each origin
// discontinuity, and EXT-X-DISCONTINUITY-SEQUENCE counts both kinds already
// before it (discontinuitiesBefore).
func Media(periods []index.TimelinePeriod, o MediaOptions) []byte {
	base := strings.TrimRight(o.GatewayBaseURL, "/")

	run := consecutiveRun(numberPeriods(periods, o.VOD), o.VOD)
	if o.WindowSegments > 0 && len(run) > o.WindowSegments {
		run = run[len(run)-o.WindowSegments:]
	}

	// EXT-X-VERSION 6 is required for EXT-X-MAP in a media playlist; plain
	// MPEG-TS playlists remain at 3 for maximum client compatibility.
	version := 3
	for _, p := range periods {
		if p.InitPath != "" {
			version = 6
		}
	}

	targetDur := o.TargetDuration
	if targetDur <= 0 {
		segs := make([]index.SegmentState, len(run))
		for i, e := range run {
			segs[i] = e.seg
		}
		targetDur = ceilMaxDuration(segs)
	}

	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	fmt.Fprintf(&b, "#EXT-X-VERSION:%d\n", version)
	fmt.Fprintf(&b, "#EXT-X-TARGETDURATION:%d\n", targetDur)

	var mediaSeq int64
	var discSeq int
	if len(run) > 0 {
		mediaSeq = run[0].msn
		discSeq = discontinuitiesBefore(periods, run[0])
	}
	fmt.Fprintf(&b, "#EXT-X-MEDIA-SEQUENCE:%d\n", mediaSeq)

	if discSeq > 0 {
		fmt.Fprintf(&b, "#EXT-X-DISCONTINUITY-SEQUENCE:%d\n", discSeq)
	}
	if o.VOD {
		b.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	}

	lines := segmentLines{
		extinf: "#EXTINF:%.6f,\n",
		uri: func(e playlistEntry) (string, error) {
			p := periods[e.periodIdx]
			return gwurl.Versioned(gwurl.SegmentURL(base, o.ChannelID, p.PeriodID, o.RepID, e.seg.SegNo, segmentExt(e.seg)), o.version(p.PeriodID, p.ASID)), nil
		},
		initURI: func(e playlistEntry) (string, error) {
			if p := periods[e.periodIdx]; p.InitPath != "" {
				return gwurl.Versioned(gwurl.InitURL(base, o.ChannelID, p.PeriodID, o.RepID), o.version(p.PeriodID, p.ASID)), nil
			}
			return "", nil
		},
		keyLine: func(s index.SegmentState) (string, error) { return keyLineFor(s, o.KeyProxyBase), nil },
	}
	// The served URIs and key lines cannot fail.
	_ = lines.write(&b, run)

	if o.VOD {
		b.WriteString("#EXT-X-ENDLIST\n")
	}

	return []byte(b.String())
}

// segmentLines writes the segment section of a media playlist, served or
// local alike; how a segment, its init and its key are addressed is what
// differs between the two.
type segmentLines struct {
	// extinf formats a segment's duration, as the EXTINF line.
	extinf string
	// uri addresses a segment.
	uri func(playlistEntry) (string, error)
	// initURI addresses a segment's init, or is "" for a self-contained one.
	initURI func(playlistEntry) (string, error)
	// keyLine is the EXT-X-KEY a segment needs, or "" for a clear one.
	keyLine func(index.SegmentState) (string, error)
}

// write writes entries, in order, each preceded by the tags that change at
// it:
//
//   - EXT-X-DISCONTINUITY where a period ends, the numbering skips, or the
//     origin marked a discontinuity. Never before the first entry: that
//     break is from a segment the reader never saw.
//   - EXT-X-MAP at the first entry, at a period boundary, and wherever the
//     init changes. An init is stored clear, so an encryption key in force is
//     ended first, or a reader would apply it to the init too.
//   - EXT-X-KEY wherever the key changes, METHOD=NONE when encryption stops,
//     or a reader would keep applying the previous key.
func (l segmentLines) write(b *strings.Builder, entries []playlistEntry) error {
	lastKey, lastInit := "", ""
	for i, e := range entries {
		s := e.seg
		boundary := i > 0 && e.periodIdx != entries[i-1].periodIdx
		if i > 0 && (boundary || s.SegNo != entries[i-1].seg.SegNo+1 || s.Discontinuity) {
			b.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		init, err := l.initURI(e)
		if err != nil {
			return err
		}
		if init != "" && (i == 0 || boundary || init != lastInit) {
			if lastKey != "" {
				b.WriteString("#EXT-X-KEY:METHOD=NONE\n")
				lastKey = ""
			}
			fmt.Fprintf(b, "#EXT-X-MAP:URI=%q\n", init)
		}
		key, err := l.keyLine(s)
		if err != nil {
			return err
		}
		if key != lastKey {
			if key == "" {
				b.WriteString("#EXT-X-KEY:METHOD=NONE\n")
			} else {
				b.WriteString(key + "\n")
			}
		}
		uri, err := l.uri(e)
		if err != nil {
			return err
		}
		fmt.Fprintf(b, l.extinf, segmentDuration(s))
		b.WriteString(uri + "\n")
		lastInit, lastKey = init, key
	}
	return nil
}

// discontinuitiesBefore is the EXT-X-DISCONTINUITY-SEQUENCE of a playlist
// that opens with head: the discontinuities up to and including head's own,
// whose tag the playlist leaves out because it would describe a break from a
// segment the client never saw. RFC 8216 §6.2.2 requires the value to count
// every discontinuity tag removed from the playlist, so each segment still in
// it keeps its discontinuity sequence number as the window slides.
//
// A discontinuity is either a period boundary — every period before head's
// that holds segments ended in one — or an origin discontinuity inside a
// period. One on a period's first segment is that period's boundary, or
// opens the stream, and is not counted a second time.
func discontinuitiesBefore(periods []index.TimelinePeriod, head playlistEntry) int {
	n := 0
	for i, p := range periods[:head.periodIdx+1] {
		if i < head.periodIdx {
			n++
		}
		for _, d := range p.Discontinuities {
			if d != p.First && (i < head.periodIdx || d <= head.seg.SegNo) {
				n++
			}
		}
	}
	return n
}

// keyLineFor renders the EXT-X-KEY tag a segment needs, or "" when the segment
// is cleartext (or no key proxy is configured to publish).
//
// The IV is always emitted explicitly rather than relying on the client
// deriving it from the media sequence number: the gateway renumbers segments
// relative to the origin, so an implicit IV would be computed from the wrong
// value and decryption would silently produce garbage.
func keyLineFor(s index.SegmentState, keyProxyBase string) string {
	if s.KeyURI == "" || keyProxyBase == "" {
		return ""
	}
	uri := strings.TrimRight(keyProxyBase, "/") + "/" + hlskey.KeyID(s.KeyURI)
	return fmt.Sprintf("#EXT-X-KEY:METHOD=AES-128,URI=%q,IV=0x%s", uri, hex.EncodeToString(s.IV))
}

// segmentDuration returns the segment's duration in seconds. For TS sources
// this round-trips the origin's EXTINF, which was stored as a PTS span at
// timescale 90000.
func segmentDuration(s index.SegmentState) float64 {
	if s.Timescale == 0 {
		return 0
	}
	d := float64(s.EndPTS-s.StartPTS) / float64(s.Timescale)
	if d < 0 {
		return 0
	}
	return d
}

// segmentExt returns the stored extension so the outbound URI matches the file
// actually on disk.
func segmentExt(s index.SegmentState) string {
	return store.FormatOfPath(s.Path).Ext()
}

// ceilMaxDuration returns the smallest integer >= the longest segment duration,
// which is the floor RFC 8216 places on EXT-X-TARGETDURATION.
func ceilMaxDuration(segs []index.SegmentState) int {
	max := 0.0
	for _, s := range segs {
		if d := segmentDuration(s); d > max {
			max = d
		}
	}
	return int(math.Ceil(max))
}

// StickyTargetDuration tracks EXT-X-TARGETDURATION per representation and only
// ever lets it grow.
//
// RFC 8216 §4.3.3.1 requires the advertised target duration to bound every
// EXTINF in the playlist, and clients cache it across reloads. Recomputing it
// per request from the current window can shrink it below a previously
// advertised value, which players surface as intermittent, hard-to-diagnose
// stalls. The zero value is ready to use.
type StickyTargetDuration struct {
	mu  sync.Mutex
	max map[string]int
}

// Get returns the target duration to advertise for repID given the segments
// about to be rendered, never returning less than any earlier call for the same
// representation.
func (s *StickyTargetDuration) Get(repID string, segs []index.SegmentState) int {
	d := ceilMaxDuration(segs)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.max == nil {
		s.max = make(map[string]int)
	}
	if d > s.max[repID] {
		s.max[repID] = d
	}
	return s.max[repID]
}

// Forget drops what was remembered for every representation whose key starts
// with prefix, so an owner that keys by "{channel}/{rep}" can release a whole
// channel at once.
func (s *StickyTargetDuration) Forget(prefix string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key := range s.max {
		if strings.HasPrefix(key, prefix) {
			delete(s.max, key)
		}
	}
}

// audioName is the NAME attribute of an audio rendition. A name that
// hlsdesc.QuotableName accepts is written as it is, because a quoted-string has
// no escape and %q would double a backslash and escape what it calls
// unprintable. Any other name is written with %q, which keeps it on one line
// inside its quotes.
func audioName(name string) string {
	if hlsdesc.QuotableName(name) {
		return `NAME="` + name + `"`
	}
	return fmt.Sprintf("NAME=%q", name)
}
