package export

import (
	"context"

	"github.com/a840817a/sluice/internal/mp4mux"
)

// TrackSource turns one selected Representation into the mp4mux.Tracks it
// contributes to the file, in output order: a plain Representation gives one,
// a muxed one gives its video and its embedded audio. The implementations are
// fmp4Source (clear fMP4), decryptSource (fMP4 decrypted in memory with the
// channel's content keys) and tsSource (MPEG-TS, decrypted if AES-128 and
// demuxed); Inspect picks one per Representation and the writer does not
// care which.
//
// A source whose stored segment feeds several tracks (muxed fMP4 and MPEG-TS)
// implements mp4mux.Source and returns mp4mux.Group of
// it: the group loads each segment once for all of its tracks. Inspect picks
// which tracks the source emits when it builds it (roles for fMP4).
type TrackSource interface {
	// Open builds the tracks. readFile reads a stored file.
	Open(readFile func(path string) ([]byte, error)) ([]mp4mux.Track, error)
}

// FMP4Seg is one stored fMP4 media segment of a source.
type FMP4Seg struct {
	Stretch int
	// Init is the init segment that applies from this segment on.
	Init []byte
	Path string
}

// fmp4Source is a clear fMP4 Representation read from files as they are.
type fmp4Source struct {
	init []byte
	segs []FMP4Seg
	// roles are the handler types of the traks to export, in output order:
	// "vide", then "soun" for the embedded audio of a muxed Representation.
	roles []string
}

func (s *fmp4Source) Open(readFile func(string) ([]byte, error)) ([]mp4mux.Track, error) {
	ms := make([]mp4mux.FMP4Segment, len(s.segs))
	for i, g := range s.segs {
		path := g.Path
		ms[i] = mp4mux.FMP4Segment{
			Stretch: g.Stretch,
			Init:    g.Init,
			Load: func(ctx context.Context, _ bool) ([]byte, error) {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				return readFile(path)
			},
		}
	}
	return mp4mux.NewFMP4Tracks(s.init, ms, s.roles)
}
