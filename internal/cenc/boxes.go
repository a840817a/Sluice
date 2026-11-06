package cenc

import (
	"errors"

	"github.com/a840817a/sluice/internal/mp4box"
)

// Errors returned by this package. Each is wrapped with detail; test with
// errors.Is.
var (
	// ErrUnsupportedScheme is a protection scheme other than cenc and cbcs,
	// or a seig sample group this package cannot apply.
	ErrUnsupportedScheme = errors.New("unsupported protection scheme")
	// ErrNoSampleEncryption is a protected track fragment without senc.
	ErrNoSampleEncryption = errors.New("protected samples without sample encryption box")
	// ErrMalformed is a box structure that cannot be parsed.
	ErrMalformed = mp4box.ErrMalformed
)

func malformed(format string, a ...any) error { return mp4box.Malformed(format, a...) }

// The box walker is shared with the other MP4 code.
type (
	box    = mp4box.Box
	reader = mp4box.Reader
)

var (
	boxes      = mp4box.Parse
	children   = mp4box.Children
	child      = mp4box.Child
	fullHeader = mp4box.FullHeader
	newReader  = mp4box.NewReader
)

// piffSencUUID is the usertype of the PIFF 1.1 SampleEncryptionBox.
var piffSencUUID = [16]byte{0xA2, 0x39, 0x4F, 0x52, 0x5A, 0x9B, 0x4F, 0x14, 0xA2, 0x44, 0x6C, 0x42, 0x7C, 0x64, 0x8D, 0xF4}
