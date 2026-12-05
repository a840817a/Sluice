// Package mp4mux turns fragmented MP4 sample sources into one regular
// progressive MP4 (ftyp, moov, mdat; moov first) without re-encoding.
//
// A source is a Track: an ordered list of segments, each of which yields a
// Fragment of samples. Plan reads every segment once, without payload, and
// builds the sample tables as columns; Layout.WriteTo then streams the file,
// loading one segment per track at a time. The package knows nothing about
// channels, paths or encryption: the caller supplies the Tracks, and internal/export
// builds them from clear fMP4, fMP4 decrypted in memory, and demuxed MPEG-TS.
package mp4mux

import (
	"context"
	"errors"
	"fmt"

	"github.com/a840817a/sluice/internal/mp4box"
)

// Codes of the typed errors Plan returns.
const (
	// CodeTimelineRegression is a decode time that runs backwards by more
	// than one sample inside a stretch.
	CodeTimelineRegression = "timeline_regression"
	// CodeCodecParamsDiffer is a sample entry that changes between stretches
	// in a way one stsd cannot describe, a role missing from a later init,
	// or a timescale or edit-list change inside a stretch.
	CodeCodecParamsDiffer = "codec_params_differ"
)

// Error is a failure with a stable code that callers can report.
type Error struct {
	Code   string
	Detail string
}

func (e *Error) Error() string { return e.Code + ": " + e.Detail }

func newError(code, format string, a ...any) *Error {
	return &Error{Code: code, Detail: fmt.Sprintf(format, a...)}
}

// ErrMalformed is media the muxer cannot use: a box structure that cannot
// be parsed, a sample that does not lie where its fragment says, or timing
// and sizes the output cannot represent. Export reports it as malformed
// media, not as an I/O failure.
var ErrMalformed = mp4box.ErrMalformed

// ErrInternal is a bug, in what Plan was given or in the muxer itself:
// tracks it cannot have been meant to mux, or output that does not match
// its own plan. It is neither the media's fault nor the disk's.
var ErrInternal = errors.New("mp4mux: internal error")

// internalErr reports a bug: the detail after ErrInternal's text.
func internalErr(format string, a ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrInternal}, a...)...)
}

func malformed(format string, a ...any) error { return mp4box.Malformed(format, a...) }

// TrackSpec is what the muxer needs to know about a track besides its samples.
type TrackSpec struct {
	// Handler is the hdlr handler type: "vide", "soun", ...
	Handler string
	// Timescale is the ticks per second of Fragment times. The output track
	// keeps the first stretch's timescale.
	Timescale     uint32
	Width, Height uint32 // pixels; zero for audio
	// Language is an ISO 639-2/T code; empty means "und".
	Language string
	// MediaTime is the init's edit list media_time in ticks (zero without
	// one): the source presents sample time tfdt+CTS-MediaTime.
	MediaTime int64
	// Stsd is the complete stsd box, copied to the output unchanged.
	Stsd []byte
	// Hdlr and MediaHeader (vmhd, smhd, ...) are complete boxes copied to
	// the output; nil makes the muxer write a standard one.
	Hdlr        []byte
	MediaHeader []byte
}

// Sample is one media sample of a Fragment.
type Sample struct {
	Size uint32
	Dur  uint32
	// CTS is the composition offset: presentation time minus decode time.
	CTS  int64
	Sync bool
	// Desc is the 1-based sample description index; zero means 1.
	Desc uint32
	// Off is where the sample's bytes start in Fragment.Data.
	Off int
}

// Fragment is the samples of one segment, in decode order.
type Fragment struct {
	// BaseDTS is the decode time of the first sample, in Timescale ticks.
	BaseDTS int64
	Samples []Sample
	// Data holds the sample bytes at Sample.Off. It is nil when the
	// fragment was read without payload.
	Data []byte
}

// SegmentRef describes one segment of a Track without loading it.
//
// A stretch is the muxer's own notion, not a domain term: a run of segments
// whose timestamps are continuous. A Period, or an HLS discontinuity inside
// one, ends a stretch and starts the next. Within a stretch every track is
// placed on one clock, so their relative offsets are kept; between stretches
// the muxer joins the clocks end to start.
type SegmentRef struct {
	// Stretch numbers the Period or discontinuity seam the segment belongs
	// to. It never decreases along a track. All tracks share one clock
	// inside a stretch; each stretch is joined to the previous one at the
	// end of its longest track.
	Stretch int
	// Spec, when not nil, replaces the track's spec from this segment on
	// (a new init segment). The first segment's nil means Track.Spec.
	Spec *TrackSpec
}

// Track is one elementary stream to mux.
type Track interface {
	// Spec is the first stretch's spec.
	Spec() TrackSpec
	Segments() []SegmentRef
	// Read loads segment seg. With payload false only the sample table is
	// needed and Data may be nil. A segment must read back the same samples
	// in both passes.
	Read(ctx context.Context, seg int, payload bool) (Fragment, error)
}
