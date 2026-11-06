package export

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/a840817a/sluice/internal/cenc"
	"github.com/a840817a/sluice/internal/mp4mux"
)

// decryptSource is a DASH Representation whose stored init or segments are
// still CENC/CBCS ciphertext (keys added after the asset went VOD, which
// ADR-0010 does not convert). Each init is rewritten as a clear one before
// the muxer parses it, and each segment is decrypted in memory as it is
// loaded. Nothing is written back and no key leaves the process.
//
// Clear inits and clear segments pass through, so a Representation whose
// Periods differ in protection works too.
type decryptSource struct {
	init []byte
	segs []FMP4Seg
	keys cenc.KeyLookup
}

// payloadKey carries, in the context given to a segment loader, whether the
// pass needs the sample bytes.
type payloadKey struct{}

// decryptTrack tells its loaders which pass they serve. Pass 1 reads only
// boxes, and decryption preserves every size and offset (ADR-0010), so it
// parses ciphertext as it is and spends no AES on it.
type decryptTrack struct{ *mp4mux.FMP4Track }

func (t decryptTrack) Read(ctx context.Context, seg int, payload bool) (mp4mux.Fragment, error) {
	return t.FMP4Track.Read(context.WithValue(ctx, payloadKey{}, payload), seg, payload)
}

// initDecoder is what one init segment says about decrypting its segments.
type initDecoder struct {
	clear []byte
	prot  *cenc.TrackProtection // nil: the init is clear
}

func newInitDecoder(raw []byte) (initDecoder, error) {
	tps, err := cenc.ReadInitProtection(raw)
	if err != nil {
		return initDecoder{}, err
	}
	clear, err := cenc.ClearInit(raw)
	if err != nil {
		return initDecoder{}, err
	}
	d := initDecoder{clear: clear}
	if len(tps) > 0 {
		d.prot = &tps[0]
	}
	return d, nil
}

func (s *decryptSource) Open(readFile func(string) ([]byte, error)) (mp4mux.Track, error) {
	decoders := map[string]initDecoder{}
	decoder := func(raw []byte) (initDecoder, error) {
		if d, ok := decoders[string(raw)]; ok {
			return d, nil
		}
		d, err := newInitDecoder(raw)
		if err != nil {
			return d, err
		}
		decoders[string(raw)] = d
		return d, nil
	}
	keys := s.keys
	if keys == nil {
		keys = func(cenc.KID) ([16]byte, bool) { return [16]byte{}, false }
	}
	cur, err := decoder(s.init)
	if err != nil {
		return nil, fmt.Errorf("init: %w", err)
	}
	first := cur.clear
	ms := make([]mp4mux.FMP4Segment, len(s.segs))
	for i, g := range s.segs {
		var segInit []byte
		if g.Init != nil {
			if cur, err = decoder(g.Init); err != nil {
				return nil, fmt.Errorf("segment %d init: %w", i, err)
			}
			segInit = cur.clear
		}
		path, prot := g.Path, cur.prot
		ms[i] = mp4mux.FMP4Segment{
			Stretch: g.Stretch,
			Init:    segInit,
			Load: func(ctx context.Context) ([]byte, error) {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				data, err := readFile(path)
				if err != nil {
					return nil, err
				}
				if need, _ := ctx.Value(payloadKey{}).(bool); need && prot != nil {
					if err := cenc.DecryptSegment(data, *prot, keys); err != nil {
						return nil, fmt.Errorf("decrypt %s: %w", filepath.Base(path), err)
					}
				}
				return data, nil
			},
		}
	}
	tr, err := mp4mux.NewFMP4Track(first, ms)
	if err != nil {
		return nil, err
	}
	return decryptTrack{tr}, nil
}
