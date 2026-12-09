package channel

import "github.com/a840817a/sluice/internal/gwurl"

// Health is the public summary of one channel: what a player should open and
// how many segments each representation holds. It is what
// GET /v1/channels/{id}/health returns.
type Health struct {
	ChannelID string `json:"channel_id"`
	Title     string `json:"title,omitempty"`
	Running   bool   `json:"running"`
	// SourceType is the source's protocol: "dash" or "hls".
	SourceType string `json:"source_type"`
	// ManifestURL is the URL clients should play. The gateway serves DASH
	// or HLS depending on the channel's source, so clients ask rather than
	// assume.
	ManifestURL string `json:"manifest_url"`
	// AltManifestURL is the other output format the channel also serves from
	// the same segments (HLS↔DASH), when available. Empty when the channel
	// serves only its native format (e.g. MPEG-TS HLS, or encrypted DASH).
	AltManifestURL string                   `json:"alt_manifest_url,omitempty"`
	DRM            HealthDRM                `json:"drm"`
	Periods        map[string]*HealthPeriod `json:"periods,omitempty"`
}

// HealthDRM says which DRM systems the manifest the channel serves now
// signals: a system whose switch is on and whose ContentProtection, or the
// common mp4protection one, is on an AdaptationSet or Representation that
// manifest lists (presentation.Generator.DRM decides it as the manifest is
// generated). A clear channel, a DASH decrypt channel's decrypted
// AdaptationSets, a period a hole cut out, an HLS source and a channel with
// nothing served yet signal neither, whatever the switches say. The switches
// themselves are in the channel's config.
type HealthDRM struct {
	PlayReady bool `json:"playready"`
	Widevine  bool `json:"widevine"`
}

// HealthPeriod is one period's AdaptationSets, by ID.
type HealthPeriod struct {
	AdaptationSets map[string]HealthAdaptationSet `json:"adaptation_sets"`
}

// HealthAdaptationSet is one AdaptationSet's representations, by ID.
type HealthAdaptationSet struct {
	MediaType string               `json:"media_type"`
	Reps      map[string]HealthRep `json:"reps"`
}

// HealthRep is one representation's segment counts.
type HealthRep struct {
	Published int `json:"published"`
	Committed int `json:"committed"`
	Expired   int `json:"expired"`
}

// Health reports channel id. A channel that is not running, or does not
// exist, gets the defaults and Running false: a player asking about it is
// told where it would play, not refused.
func (m *Manager) Health(id string) Health {
	h := Health{
		ChannelID:   id,
		SourceType:  SourceDASH,
		ManifestURL: gwurl.ManifestPath(id),
	}
	rt := m.running(id)
	if rt == nil {
		return h
	}
	sv := rt.Serving()
	cfg := sv.Config
	h.Running = true
	h.Title = cfg.Title
	if cfg.IsHLS() {
		h.SourceType = SourceHLS
	}
	where := m.presentations.Offerings(sv.Channel)
	h.ManifestURL, h.AltManifestURL = where.Native, where.Alt
	h.DRM.PlayReady, h.DRM.Widevine = m.presentations.DRM(sv.Channel)
	h.Periods = make(map[string]*HealthPeriod)

	// The index that describes what the channel can actually serve: after a
	// VOD transition that is the full-history index, not the live window the
	// ring still holds.
	//
	// Layout rather than ForEachRep, which never yields an AdaptationSet
	// that has no representations; such a set is reachable
	// (index/rebuilder.go creates it before reading its directory), and
	// health must still report it, as an empty map.
	for _, pl := range sv.Index.Layout() {
		hp := &HealthPeriod{AdaptationSets: make(map[string]HealthAdaptationSet)}
		for _, as := range pl.AdaptationSets {
			ha := HealthAdaptationSet{MediaType: as.MediaType, Reps: make(map[string]HealthRep)}
			for _, rep := range as.Reps {
				ha.Reps[rep.ID] = HealthRep{Published: rep.Published, Committed: rep.Committed, Expired: rep.Expired}
			}
			hp.AdaptationSets[as.ID] = ha
		}
		h.Periods[pl.ID] = hp
	}
	return h
}
