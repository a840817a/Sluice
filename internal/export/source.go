package export

import (
	"context"

	"github.com/a840817a/sluice/internal/mp4mux"
)

// TrackSource turns one selected Representation into an mp4mux.Track.
// This is the seam later phases extend: a source that decrypts each segment
// as it loads it, or one that demuxes MPEG-TS, replaces fmp4Source and
// changes neither Inspect's reasons nor the writer.
type TrackSource interface {
	// Open builds the track. readFile reads a stored file.
	Open(readFile func(path string) ([]byte, error)) (mp4mux.Track, error)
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
}

func (s *fmp4Source) Open(readFile func(string) ([]byte, error)) (mp4mux.Track, error) {
	ms := make([]mp4mux.FMP4Segment, len(s.segs))
	for i, g := range s.segs {
		path := g.Path
		ms[i] = mp4mux.FMP4Segment{
			Stretch: g.Stretch,
			Init:    g.Init,
			Load: func(ctx context.Context) ([]byte, error) {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				return readFile(path)
			},
		}
	}
	return mp4mux.NewFMP4Track(s.init, ms)
}
