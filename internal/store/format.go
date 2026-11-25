package store

import (
	"path/filepath"

	"github.com/a840817a/sluice/internal/validate"
)

// Format is the container a media segment's bytes are in. It decides which
// structural validation runs, which extension the file is stored under, and
// which media type serves it, so the code that writes a segment and the code
// that reads one back cannot disagree about any of them.
//
// FormatFMP4 is the zero value on purpose: every DASH construction site keeps
// producing fMP4 tasks without naming the field.
type Format uint8

const (
	FormatFMP4 Format = iota
	FormatTS
	FormatWebVTT
)

// formats lists every Format in lookup order: where one segment number has
// files in several formats, the earliest wins.
var formats = []Format{FormatFMP4, FormatTS, FormatWebVTT}

// Ext is the extension a segment of this format is stored under.
func (f Format) Ext() string {
	switch f {
	case FormatTS:
		return ExtTS
	case FormatWebVTT:
		return ExtVTT
	default:
		return ExtFMP4
	}
}

// ContentType is the media type a segment of this format is served as.
func (f Format) ContentType() string {
	switch f {
	case FormatTS:
		return "video/mp2t"
	case FormatWebVTT:
		return "text/vtt"
	default:
		return "video/mp4"
	}
}

func (f Format) String() string {
	switch f {
	case FormatTS:
		return "ts"
	case FormatWebVTT:
		return "webvtt"
	default:
		return "fmp4"
	}
}

// NeedsInit reports whether segments of this format are unplayable without
// the representation's initialization segment.
func (f Format) NeedsInit() bool { return f == FormatFMP4 }

// TimedByContainer reports whether a segment's start time is in its own bytes
// (the tfdt box of fMP4). A segment of any other format has no timing of its
// own, so it can be placed on the timeline only through a sidecar record.
func (f Format) TimedByContainer() bool { return f == FormatFMP4 }

// Validate checks that data is a segment of this format. ciphertext reports
// that data is still encrypted, which can only be checked for length. It
// returns the segment's start time from its container, in the track's
// timescale, which is zero for a format that is not TimedByContainer.
func (f Format) Validate(data []byte, ciphertext bool) (containerStartPTS int64, err error) {
	switch f {
	case FormatTS:
		if ciphertext {
			return 0, validate.ValidateTSEncrypted(data)
		}
		return 0, validate.ValidateTS(data)
	case FormatWebVTT:
		return 0, validate.ValidateWebVTT(data)
	default:
		info, err := validate.ValidateSegment(data)
		if err != nil {
			return 0, err
		}
		return int64(info.BaseMediaDecodeTime), nil
	}
}

// FormatOfPath is the format of the segment file at path, by its extension.
// An extension it does not know is fMP4, the default format.
func FormatOfPath(path string) Format {
	ext := filepath.Ext(path)
	for _, f := range formats {
		if f.Ext() == ext {
			return f
		}
	}
	return FormatFMP4
}
