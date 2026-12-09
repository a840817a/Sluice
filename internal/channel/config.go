package channel

import gocfg "github.com/a840817a/sluice/internal/config"

// Header represents a single HTTP header name/value pair.
type Header struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Source protocols a channel can ingest from.
const (
	// SourceDASH ingests an origin MPD. It is the meaning of an empty
	// SourceType.
	SourceDASH = "dash"
	// SourceHLS ingests an origin HLS master or media playlist.
	SourceHLS = "hls"
)

// Key modes: what the gateway does with encrypted content.
const (
	// KeyModePassthrough stores segments encrypted. For HLS AES-128 it also
	// proxies key requests; for DASH the license proxy serves the players. It
	// is the default, and the meaning of an empty KeyMode.
	KeyModePassthrough = "passthrough"
	// KeyModeDecrypt decrypts segments during ingest and stores cleartext.
	KeyModeDecrypt = "decrypt"
)

// Config holds the per-channel configuration stored in channels.json.
//
// Its JSON tags are also the admin API's request and response format, so a
// renamed or retagged field breaks both stored configs and API clients.
type Config struct {
	Title string `json:"title,omitempty"`
	// SourceType selects the source protocol: "dash" (or empty) or "hls".
	SourceType string `json:"source_type,omitempty"`
	// KeyMode selects how encrypted sources are handled: "passthrough" (or
	// empty) keeps segments encrypted on disk (for HLS AES-128 it rewrites
	// EXT-X-KEY to the gateway's key proxy); "decrypt" decrypts during ingest and
	// republishes in the clear. It is set when the channel is created and never
	// changes afterwards.
	KeyMode string `json:"key_mode,omitempty"`
	// ContentKeys are "kid:key" pairs (32 hex digits each) for decrypting a DASH
	// source. Only DASH channels in decrypt mode carry them. They are secrets:
	// responses show ContentKeyIDs instead (see PublicConfig).
	ContentKeys []string `json:"content_keys,omitempty"`
	// SourceURL is the source URL: the MPD URL for DASH channels, the
	// playlist URL for HLS channels.
	SourceURL           string `json:"source_url"`
	PlayReadyLicenseURL string `json:"playready_license_url"`
	WidevineLicenseURL  string `json:"widevine_license_url"`
	// EnablePlayReady and EnableWidevine are pointers so that a create or edit
	// request can leave them out and get the default, both DRM systems
	// disabled (defaultDRMSwitch): intake fills a missing one in
	// (withDefaults), so a config the store holds names both.
	EnablePlayReady *bool    `json:"enable_playready,omitempty"`
	EnableWidevine  *bool    `json:"enable_widevine,omitempty"`
	FetchHeaders    []Header `json:"fetch_headers,omitempty"`   // injected into origin MPD/segment requests
	LicenseHeaders  []Header `json:"license_headers,omitempty"` // injected into DRM license proxy requests
	ForwardClientIP bool     `json:"forward_client_ip"`
	Enabled         bool     `json:"enabled"`
	// IsVOD is set to true after a successful live→VOD transition so the gateway
	// can restore VOD mode (using an unbounded ring buffer) after a restart.
	IsVOD bool `json:"is_vod,omitempty"`
	// History is how much of the channel's past stays available: "all",
	// "limited" or "window". Empty inherits the gateway's store block, which
	// then also supplies the limits; see EffectiveHistory. It does not decide
	// whether the channel transitions to VOD when the origin ends, only how
	// much history the live channel still holds when it does.
	History string `json:"history,omitempty"`
	// HistoryMaxAge and HistoryMaxBytes are the limits of history "limited",
	// as a Go duration such as "168h" and a size such as "500GiB". Either may
	// be left out, not both. Any other mode, inherit included, takes neither.
	HistoryMaxAge   string `json:"history_max_age,omitempty"`
	HistoryMaxBytes string `json:"history_max_bytes,omitempty"`
}

// BoolPtr returns a pointer to b for optional JSON booleans.
func BoolPtr(b bool) *bool {
	return &b
}

// HeaderMap flattens a header list into the map form the fetch, watcher and key
// packages apply to outbound requests. Nameless entries are dropped: the admin
// UI submits a blank row for every unfilled slot in the form.
func HeaderMap(hs []Header) map[string]string {
	m := make(map[string]string, len(hs))
	for _, h := range hs {
		if h.Name != "" {
			m[h.Name] = h.Value
		}
	}
	return m
}

// IsHLS reports whether this channel ingests from an HLS source.
func (c Config) IsHLS() bool { return c.SourceType == SourceHLS }

// DecryptOnIngest reports whether encrypted segments should be decrypted
// before being stored. Defaults to false (passthrough) so segments keep their
// origin protection unless the operator opts out of it.
func (c Config) DecryptOnIngest() bool { return c.KeyMode == KeyModeDecrypt }

// IsDASHDecrypt reports whether c is a DASH source in decrypt mode, the only
// kind of channel that takes content keys.
func (c Config) IsDASHDecrypt() bool {
	return !c.IsHLS() && c.DecryptOnIngest()
}

// ContentKeyIDs lists the KIDs (lower-case hex) of the stored content keys, in
// stored order. A list that does not parse whole (ContentKeySet) has none.
func (c Config) ContentKeyIDs() []string {
	keys, err := parseContentKeys(c.ContentKeys)
	if err != nil {
		return nil
	}
	var out []string
	for _, k := range keys {
		out = append(out, k.KID.String())
	}
	return out
}

// PublicConfig is a Config as the admin API shows it: content key values are
// replaced by their KIDs.
type PublicConfig struct {
	Config
	ContentKeyIDs []string `json:"content_key_ids,omitempty"`
}

// Public returns c with its key values removed.
func (c Config) Public() PublicConfig {
	ids := c.ContentKeyIDs()
	c = cloneConfig(c)
	c.ContentKeys = nil
	return PublicConfig{Config: c, ContentKeyIDs: ids}
}

// defaultDRMSwitch is what a DRM switch left out means: off. A request gets
// it (withDefaults), every store write names it (Store.Put, Store.Update),
// and so do the accessors below. Only Store.load reads a missing switch as
// on, the meaning it had for a channel stored before the switches existed:
// no write leaves one out any more, so a missing one on disk is that old.
const defaultDRMSwitch = false

// fillDRMSwitches names v for each DRM switch c leaves out.
func (c *Config) fillDRMSwitches(v bool) {
	if c.EnablePlayReady == nil {
		c.EnablePlayReady = BoolPtr(v)
	}
	if c.EnableWidevine == nil {
		c.EnableWidevine = BoolPtr(v)
	}
}

// PlayReadyEnabled reports whether the channel enables PlayReady.
func (c Config) PlayReadyEnabled() bool {
	if c.EnablePlayReady == nil {
		return defaultDRMSwitch
	}
	return *c.EnablePlayReady
}

// WidevineEnabled reports whether the channel enables Widevine.
func (c Config) WidevineEnabled() bool {
	if c.EnableWidevine == nil {
		return defaultDRMSwitch
	}
	return *c.EnableWidevine
}

// historyConfig is the channel's own three history values, unparsed.
func (c Config) historyConfig() gocfg.HistoryConfig {
	return gocfg.HistoryConfig{
		History:  gocfg.HistoryMode(c.History),
		MaxAge:   c.HistoryMaxAge,
		MaxBytes: c.HistoryMaxBytes,
	}
}

// EffectiveHistory is the history the channel runs under: def, the gateway's
// store block, when the channel sets no mode, else the channel's own three
// values parsed. It never mixes the two: a channel that sets a mode owns its
// limits, and one that sets none owns nothing. A channel value that does not
// parse (validation keeps one out of the store, a hand-edited file could
// not) is all: a value nobody can read must never resolve to a mode that
// deletes, as def might. The launch log warns of it (historyUnparsable).
func (c Config) EffectiveHistory(def gocfg.HistoryConfig) gocfg.HistoryConfig {
	if c.History == "" {
		return def
	}
	h, err := gocfg.ParseHistory("", c.historyConfig())
	if err != nil {
		return gocfg.HistoryConfig{History: gocfg.HistoryAll}
	}
	return h
}

// historyUnparsable is why the channel's own history values do not parse,
// or nil when they do or it sets none.
func (c Config) historyUnparsable() error {
	if c.History == "" {
		return nil
	}
	_, err := gocfg.ParseHistory("", c.historyConfig())
	return err
}
