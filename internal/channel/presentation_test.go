package channel

import (
	"context"
	"errors"
	"testing"

	"github.com/a840817a/sluice/internal/hlsdesc"
	"github.com/a840817a/sluice/internal/hlsingest"
	"github.com/a840817a/sluice/internal/hlskey"
	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/index/indextest"
	"github.com/a840817a/sluice/internal/presentation"
)

// A DASH source whose MPD has not been fetched yet is servable both ways but
// not ready.
func TestTracksBeforeFirstMPD(t *testing.T) {
	rt := newRuntime("", Config{}, &ingestPipeline{index: index.NewChannelIndex(index.PublishAVBarrier, index.Retention{})})
	if p := rt.Serving().Tracks; !p.ServesHLS || !p.ServesDASH || p.Ready {
		t.Errorf("DASH before its first MPD = %+v, want servable both ways and not ready", p)
	}
}

// The key proxy serves only a passthrough HLS channel's own keys.
func TestResolveKeyRefusesWhatItMustNot(t *testing.T) {
	keys := hlskey.NewCache(nil, nil, "")
	for _, tc := range []struct {
		name string
		rt   *channelRuntime
		want error
	}{
		{"DASH channel", newRuntime("", Config{}, &ingestPipeline{}), ErrNoKeyProxy},
		{"HLS without a key cache", newRuntime("", Config{}, &ingestPipeline{hls: &hlsingest.Watcher{}}), ErrNoKeyProxy},
		{"decrypt on ingest", func() *channelRuntime {
			rt := newRuntime("", Config{}, &ingestPipeline{hls: &hlsingest.Watcher{}, keys: keys})
			rt.setConfig(Config{KeyMode: KeyModeDecrypt})
			return rt
		}(), ErrNoKeyProxy},
		{"key ID never issued", func() *channelRuntime {
			rt := newRuntime("", Config{}, &ingestPipeline{hls: &hlsingest.Watcher{}, keys: keys})
			rt.setConfig(Config{KeyMode: KeyModePassthrough})
			return rt
		}(), ErrUnknownKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tc.rt.ResolveKey(context.Background(), "k1"); !errors.Is(err, tc.want) {
				t.Errorf("ResolveKey error = %v, want %v", err, tc.want)
			}
		})
	}
}

// Status decorates an HLS source's tracks from the same Presentation the
// playlists are rendered from.
func TestBuildTracksDecoratesHLSFromThePresentation(t *testing.T) {
	ci := index.NewChannelIndex(index.PublishImmediately, index.Retention{})
	indextest.Publish(t, ci, indextest.Segs(index.RepRef{PeriodID: "0", ASID: "0", RepID: "v0", MediaType: index.MediaVideo}, seg(1))...)
	sv := Serving{Channel: presentation.Channel{IsHLSSource: true, Tracks: presentation.Tracks{
		Variants: []hlsdesc.Variant{{RepID: "v0", Codecs: "avc1.64001f", Width: 1280, Height: 720}},
	}}}

	tracks := buildTracks(sv, ci)
	if len(tracks) != 1 || tracks[0].Codecs != "avc1.64001f" || tracks[0].Width != 1280 {
		t.Errorf("tracks = %+v, want v0 decorated from the presentation", tracks)
	}
}
