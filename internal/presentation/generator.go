package presentation

import (
	"errors"
	"os"
	"strings"
	"time"

	"github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/gwurl"
	"github.com/a840817a/sluice/internal/hlsingest"
	"github.com/a840817a/sluice/internal/hlsout"
	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/manifest"
	"github.com/a840817a/sluice/internal/mp4codec"
	imdp "github.com/a840817a/sluice/internal/mpd"
)

// Errors from the renderers, matched with errors.Is. The error a renderer
// returns reads as the reason a player or an operator should see.
var (
	// ErrNotServed: the channel cannot produce this output at all.
	ErrNotServed = errors.New("output not served")
	// ErrNotReady: the channel can produce this output, but has nothing to
	// put in it yet.
	ErrNotReady = errors.New("output not ready")
)

// unavailable is an ErrNotServed or ErrNotReady carrying its reason.
type unavailable struct {
	kind   error
	reason string
}

func (e *unavailable) Error() string { return e.reason }
func (e *unavailable) Unwrap() error { return e.kind }

func notServed(reason string) error { return &unavailable{ErrNotServed, reason} }
func notReady(reason string) error  { return &unavailable{ErrNotReady, reason} }

// Generator renders channels' DASH manifests and HLS playlists under one
// gateway configuration. It is safe for concurrent use.
type Generator struct {
	baseURL      string
	window       index.Window
	pollInterval time.Duration
	// targetDuration keeps each HLS representation's advertised
	// EXT-X-TARGETDURATION monotonically non-decreasing across reloads. Keys
	// are "{channelID}/{repID}".
	targetDuration hlsout.StickyTargetDuration
}

// NewGenerator returns a Generator for the gateway configured by cfg.
func NewGenerator(cfg config.Config) *Generator {
	return &Generator{
		baseURL:      cfg.Server.BaseURL,
		window:       index.Window{Depth: cfg.Window.Depth, SafeEdge: cfg.Window.SafeEdgeBuffer},
		pollInterval: cfg.Origin.PollInterval,
	}
}

// DASHNow renders ch's DASH manifest from a snapshot of its index taken now.
func (g *Generator) DASHNow(ch Channel) ([]byte, error) {
	// Synthesis decides which representations exist and at what timescale, and
	// generation builds their timelines; reading the index twice let those two
	// answers come from two different instants while ingest kept committing in
	// between.
	return g.DASH(ch, ch.Index.Snapshot())
}

// DASH renders ch's DASH manifest from snap, a snapshot of ch.Index. A caller
// that writes other artifacts from the same snapshot passes it here so that
// they all describe the same segments.
//
// A DASH source has a manifest only once its origin MPD has been fetched; an
// fMP4 HLS source has one only once a segment is published, because its MPD is
// synthesized from the discovered variants and the index (ADR-0002).
func (g *Generator) DASH(ch Channel, snap index.Snapshot) ([]byte, error) {
	p, cfg, err := g.dashInput(ch, snap)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, notReady("manifest not yet available")
	}
	return manifest.Generate(p, snap, cfg)
}

// dashInput is the description and configuration DASH generates ch's manifest
// from, with the description nil while there is none yet. VODCuts asks the
// same, so what it reports is what the manifest does.
func (g *Generator) dashInput(ch Channel, snap index.Snapshot) (*imdp.ParsedMPD, manifest.GeneratorConfig, error) {
	if err := servesDASH(ch); err != nil {
		return nil, manifest.GeneratorConfig{}, err
	}
	w := g.window
	if ch.KeepAll {
		w.Depth = 24 * time.Hour
	}

	p := ch.ParsedMPD
	origType := imdp.PresentationDynamic // an HLS source has no origin MPD to ask
	if ch.IsHLSSource {
		p = g.describeHLSTracks(ch, snap)
	} else if p != nil {
		origType = p.Type
	}

	return p, manifest.GeneratorConfig{
		GatewayBaseURL:              g.baseURL,
		ChannelID:                   ch.ID,
		LicenseURL:                  licenseURL(g.baseURL, ch.ID, "playready", ch.PlayReady),
		WidevineLicenseURL:          licenseURL(g.baseURL, ch.ID, "widevine", ch.Widevine),
		DisablePlayReady:            !ch.PlayReady,
		DisableWidevine:             !ch.Widevine,
		Window:                      w,
		FallbackMinimumUpdatePeriod: g.pollInterval,
		Mode:                        manifest.OutputMode(origType, ch.VOD, ch.StaticIngesting),
		FinalDuration:               ch.FinalDuration,
		StaticIngestStart:           ch.StaticIngestStart,
		URLVersion:                  ch.URLVersion,
	}, nil
}

// DRM reports which of PlayReady and Widevine ch's served manifests signal:
// manifest.SignalledDRM of what DASH would generate the manifest from now,
// the same description, snapshot and configuration (dashInput). The other
// outputs signal neither: an HLS source's DASH manifest is described without
// ContentProtection (and describing it reads init files, which a health
// check should not), and HLS playlists carry only AES-128 keys.
func (g *Generator) DRM(ch Channel) (playReady, widevine bool) {
	if ch.IsHLSSource || ch.Index == nil {
		return false, false
	}
	snap := ch.Index.Snapshot()
	p, cfg, err := g.dashInput(ch, snap)
	if err != nil || p == nil {
		return false, false
	}
	return manifest.SignalledDRM(p, snap, cfg)
}

// describeHLSTracks lays out the tracks of an fMP4 HLS channel, or nil
// when nothing is published yet. HLS carries no MPD, so the structure comes
// from the discovered variants and the timeline from the segment index.
//
// Demuxed audio renditions become a separate audio AdaptationSet, so the DASH
// output carries audio too (not just the video track).
func (g *Generator) describeHLSTracks(ch Channel, snap index.Snapshot) *imdp.ParsedMPD {
	return manifest.DescribeHLSTracks(ch.Tracks.Variants, snap, manifest.HLSTrackOptions{
		ASID:      hlsingest.VideoASID,
		MediaType: imdp.MediaVideo,
		MimeType:  "video/mp4",
		Audio:     ch.Tracks.Renditions,
		AudioASID: hlsingest.AudioASID,
		// A stable anchor for the live edge; unused for VOD.
		AvailabilityStartTime: ch.StaticIngestStart,
		InitCodecs:            initCodecs,
	})
}

// initCodecs names the codecs of the init segment stored at path, or "" when
// it cannot be read or names none. The file is a few hundred bytes, so it is
// read on each request rather than cached: an init renewed in place is then
// never described by its predecessor.
func initCodecs(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	codecs, err := mp4codec.FromInit(data)
	if err != nil {
		return ""
	}
	return strings.Join(codecs, ",")
}

// licenseURL returns the URL of a channel's DRM license proxy, or "" when
// that DRM system is disabled for the channel.
func licenseURL(baseURL, channelID, drmType string, enabled bool) string {
	if !enabled {
		return ""
	}
	return gwurl.LicenseURL(baseURL, channelID, drmType)
}

// ForgetChannel drops the target durations remembered for channel id. The keys
// are "{channelID}/{repID}", as Media writes them.
func (g *Generator) ForgetChannel(id string) {
	g.targetDuration.Forget(id + "/")
}
