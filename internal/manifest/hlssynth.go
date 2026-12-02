package manifest

import (
	"strings"
	"time"

	"github.com/a840817a/sluice/internal/hlsdesc"
	"github.com/a840817a/sluice/internal/index"
	imdp "github.com/a840817a/sluice/internal/mpd"
)

// HLSTrackOptions says how the tracks of an HLS source are laid out.
type HLSTrackOptions struct {
	// ASID and MediaType must match how the ingest side keyed the index,
	// otherwise the generator cannot find the segments to build a timeline from.
	ASID      string
	MediaType imdp.MediaType
	// MimeType is the AdaptationSet mime type, e.g. "video/mp4".
	MimeType string
	// Audio, when non-empty, adds a separate audio AdaptationSet (demuxed
	// source). AudioASID must match how the ingest side keyed the audio index.
	Audio     []hlsdesc.Rendition
	AudioASID string
	// AvailabilityStartTime anchors a dynamic presentation. It must be stable
	// across requests — a value that moves makes the live edge jump.
	AvailabilityStartTime time.Time
	// InitCodecs names the codecs of the init segment stored at a path, as a
	// comma-separated CODECS list, or "" when it cannot. It fills in what the
	// playlists did not say: a media playlist given without its master
	// playlist has no CODECS, and a Representation without @codecs is one no
	// player can choose. Nil leaves such a Representation without @codecs.
	InitCodecs func(initPath string) string
}

// DescribeHLSTracks lays out the tracks of an HLS source as the parsed MPD
// Generate reads.
//
// An HLS source has no MPD, but what Generate needs of one is either known
// from the master playlist (representation IDs, bandwidth, codecs, resolution)
// or already in the segment index (timing). The description carries only the
// tracks: which output mode the manifest takes, and its update period and
// window, come from GeneratorConfig, and the timeline from the index.
//
// Only fMP4 sources should be published this way. MPEG-TS cannot appear in a
// DASH presentation without remuxing, which this gateway deliberately does not
// do; callers gate on that before calling.
//
// Returns nil when no variant has any published segment, since a presentation
// with nothing in it is not worth serving.
func DescribeHLSTracks(variants []hlsdesc.Variant, snap index.Snapshot, o HLSTrackOptions) *imdp.ParsedMPD {
	if len(variants) == 0 {
		return nil
	}

	p := &imdp.ParsedMPD{AvailabilityStartTime: o.AvailabilityStartTime}

	// When audio is demuxed, a variant's CODECS lists both the video and audio
	// codecs; the video AdaptationSet should advertise only the video part, and
	// the audio AdaptationSet the audio part.
	demuxed := len(o.Audio) > 0

	for _, periodID := range snap.PeriodIDs(nil) {
		var sets []*imdp.ParsedAdaptationSet

		vas := &imdp.ParsedAdaptationSet{
			ID:        o.ASID,
			MediaType: o.MediaType,
			MimeType:  o.MimeType,
		}
		for _, v := range variants {
			if !hasTimedSegments(snap, periodID, o.ASID, v.RepID) {
				continue // nothing published for this representation yet
			}
			codecs := v.Codecs
			if codecs == "" {
				codecs = o.initCodecs(snap, periodID, o.ASID, v.RepID)
			}
			if demuxed {
				codecs = videoCodecs(codecs)
			}
			vas.Representations = append(vas.Representations, &imdp.ParsedRepresentation{
				ID:        v.RepID,
				Bandwidth: v.Bandwidth,
				Codecs:    codecs,
				Width:     uint64(v.Width),
				Height:    uint64(v.Height),
				MimeType:  o.MimeType,
			})
		}
		if len(vas.Representations) > 0 {
			sets = append(sets, vas)
		}

		if demuxed {
			aas := &imdp.ParsedAdaptationSet{
				ID:        o.AudioASID,
				MediaType: imdp.MediaAudio,
				MimeType:  "audio/mp4",
			}
			for _, a := range o.Audio {
				if !hasTimedSegments(snap, periodID, o.AudioASID, a.RepID) {
					continue
				}
				// HLS names a demuxed audio track's codec only in the
				// variants' CODECS, so it is taken from there, or else from
				// the rendition's own init.
				codecs := audioCodecsFrom(variants)
				if codecs == "" {
					codecs = filterCodecs(o.initCodecs(snap, periodID, o.AudioASID, a.RepID), false)
				}
				if codecs == "" {
					codecs = "mp4a.40.2" // sensible default: AAC-LC
				}
				aas.Representations = append(aas.Representations, &imdp.ParsedRepresentation{
					ID:       a.RepID,
					Codecs:   codecs,
					MimeType: "audio/mp4",
				})
			}
			if len(aas.Representations) > 0 {
				sets = append(sets, aas)
			}
		}

		if len(sets) > 0 {
			p.Periods = append(p.Periods, &imdp.ParsedPeriod{
				ID:             periodID,
				AdaptationSets: sets,
			})
		}
	}

	if len(p.Periods) == 0 {
		return nil
	}
	return p
}

// initCodecs names the codecs of a representation's init in periodID, or ""
// when there is no InitCodecs or no published segment names an init.
func (o HLSTrackOptions) initCodecs(snap index.Snapshot, periodID, asID, repID string) string {
	if o.InitCodecs == nil {
		return ""
	}
	for _, s := range snap.Published(periodID, asID, repID) {
		if s.InitPath != "" {
			return o.InitCodecs(s.InitPath)
		}
	}
	return ""
}

// hasTimedSegments reports whether a representation has a published segment
// the index recorded a timescale for, which Generate needs to write its
// timeline.
func hasTimedSegments(snap index.Snapshot, periodID, asID, repID string) bool {
	for _, s := range snap.Published(periodID, asID, repID) {
		if s.Timescale > 0 {
			return true
		}
	}
	return false
}

// videoCodecs returns the comma-separated video codecs from a variant CODECS
// string, dropping any audio codecs (used when audio is demuxed into its own AS).
func videoCodecs(codecs string) string {
	return filterCodecs(codecs, true)
}

// audioCodecsFrom returns the audio codec found in the variants' CODECS, for an
// audio rendition whose EXT-X-MEDIA carried no codec of its own, or "" when
// no variant names one.
func audioCodecsFrom(variants []hlsdesc.Variant) string {
	for _, v := range variants {
		if a := filterCodecs(v.Codecs, false); a != "" {
			return a
		}
	}
	return ""
}

// filterCodecs keeps either the video or the audio codecs from a CODECS list.
func filterCodecs(codecs string, wantVideo bool) string {
	var kept []string
	for _, c := range strings.Split(codecs, ",") {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		if isVideoCodec(c) == wantVideo {
			kept = append(kept, c)
		}
	}
	return strings.Join(kept, ",")
}

// isVideoCodec classifies a RFC 6381 codec string as video (vs audio).
func isVideoCodec(c string) bool {
	for _, p := range []string{"avc1", "avc3", "hev1", "hvc1", "vp08", "vp09", "av01", "dvh1", "dvhe"} {
		if strings.HasPrefix(c, p) {
			return true
		}
	}
	return false
}
