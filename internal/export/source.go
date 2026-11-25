package export

import (
	"github.com/a840817a/sluice/internal/mp4mux"
)

// TrackSource turns one selected Representation into the mp4mux.Tracks it
// contributes to the file, in output order: a plain Representation gives one,
// a muxed one gives its video and its embedded audio. The implementations are
// fmp4Source (fMP4, decrypted in memory where its init says it is encrypted)
// and tsSource (MPEG-TS, decrypted if AES-128 and demuxed); Inspect picks one
// per Representation and the writer does not care which.
//
// A source whose stored segment feeds several tracks (muxed fMP4 and MPEG-TS)
// implements mp4mux.Source and returns mp4mux.Group of
// it: the group loads each segment once for all of its tracks. Inspect picks
// which tracks the source emits when it builds it (roles for fMP4).
type TrackSource interface {
	// Open builds the tracks. readFile reads a stored file.
	Open(readFile func(path string) ([]byte, error)) ([]mp4mux.Track, error)
}
