package channel

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/a840817a/sluice/internal/cenc"
	gocfg "github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/errkind"
)

// The checks a channel config must pass. They are domain invariants, not HTTP
// concerns: what counts as a usable source type, key mode, or source URL is a
// property of a channel, and the admin API is only one caller. Every error is
// an errkind.Field naming the request field at fault, and its message is what
// clients have always been shown.

// validateCreate runs every check a new channel's config must pass.
func validateCreate(c Config) error {
	if err := validateOperatorFields(c); err != nil {
		return err
	}
	return c.validateContentKeys()
}

// validateOperatorFields is validateCreate without the content key rules. An
// edit never carries key material (the stored keys are kept), so those rules
// apply to creation and to the stored config, not to the request.
func validateOperatorFields(c Config) error {
	if err := validateSourceURL(c.SourceURL); err != nil {
		return err
	}
	if err := validateSourceType(c.SourceType); err != nil {
		return err
	}
	if err := validateKeyMode(c.KeyMode); err != nil {
		return err
	}
	return validateHistory(c)
}

// validateHistory applies config.ParseHistory's rules to the channel's three
// history fields, and names the field at fault.
func validateHistory(c Config) error {
	_, err := gocfg.ParseHistory("", c.historyConfig())
	var he *gocfg.HistoryError
	if !errors.As(err, &he) {
		return err
	}
	// Every code and field is a literal so that the admin API's names can be
	// derived from these calls (TestAdminNames).
	msg := he.Error()
	switch {
	case he.Kind == gocfg.HistoryRequired:
		return errkind.Field(errkind.Invalid, "required", "history", 0, msg)
	case he.Kind == gocfg.HistoryInvalid && he.Key == "history":
		return errkind.Field(errkind.Invalid, "invalid_value", "history", 0, msg)
	case he.Kind == gocfg.HistoryInvalid && he.Key == "history_max_age":
		return errkind.Field(errkind.Invalid, "invalid_value", "history_max_age", 0, msg)
	case he.Kind == gocfg.HistoryInvalid:
		return errkind.Field(errkind.Invalid, "invalid_value", "history_max_bytes", 0, msg)
	case he.Key == "history_max_age":
		return errkind.Field(errkind.Invalid, "not_applicable", "history_max_age", 0, msg)
	default:
		return errkind.Field(errkind.Invalid, "not_applicable", "history_max_bytes", 0, msg)
	}
}

// validateContentKeys checks how key_mode, source_type and content_keys fit
// together: keys belong to DASH channels in decrypt mode, which need at least
// one, and each KID may appear once.
func (c Config) validateContentKeys() error {
	if !c.IsDASHDecrypt() {
		if len(c.ContentKeys) > 0 {
			return errkind.Field(errkind.Invalid, "not_applicable", "content_keys", 0,
				"content_keys are only allowed for a dash source with key_mode decrypt")
		}
		return nil
	}
	if len(c.ContentKeys) == 0 {
		return errkind.Field(errkind.Invalid, "required", "content_keys", 0,
			"content_keys: a dash source with key_mode decrypt needs at least one key")
	}
	_, err := parseContentKeys(c.ContentKeys)
	return err
}

// ContentKeySet is the stored content keys by KID. It is all or nothing: a
// list that does not parse whole, or names a KID twice, gives no set, because
// what the store holds was validated on the way in, so a failure here means
// it is damaged, and skipping one entry would let the duplicate check and
// decryption see different keys. The error never contains key digits.
func (c Config) ContentKeySet() (cenc.KeySet, error) {
	keys, err := parseContentKeys(c.ContentKeys)
	if err != nil {
		return nil, err
	}
	set := make(cenc.KeySet, len(keys))
	for _, k := range keys {
		set[k.KID] = k.Value
	}
	return set, nil
}

// parseContentKeys parses "kid:key" strings, rejecting a KID given twice. Its
// errors name the 1-based item at fault and never contain key digits.
func parseContentKeys(keys []string) ([]cenc.Key, error) {
	out := make([]cenc.Key, 0, len(keys))
	seen := make(map[cenc.KID]bool, len(keys))
	for i, s := range keys {
		k, err := cenc.ParseKey(s)
		if err != nil {
			return nil, errkind.Field(errkind.Invalid, "malformed_key", "content_keys", i+1,
				fmt.Sprintf("content_keys[%d]: %v", i, err))
		}
		if seen[k.KID] {
			return nil, errkind.Field(errkind.Invalid, "duplicate_kid", "content_keys", i+1,
				fmt.Sprintf("content_keys[%d]: duplicate KID %s", i, k.KID))
		}
		seen[k.KID] = true
		out = append(out, k)
	}
	return out, nil
}

// validateSourceType ensures the channel's source protocol is one we support.
// An empty value means DASH.
func validateSourceType(s string) error {
	switch s {
	case "", SourceDASH, SourceHLS:
		return nil
	}
	return errkind.Field(errkind.Invalid, "invalid_value", "source_type", 0,
		fmt.Sprintf("source_type must be %q or %q", SourceDASH, SourceHLS))
}

// validateKeyMode ensures the key mode is one we support. Empty
// means passthrough, which is the safe default: it keeps origin protection.
func validateKeyMode(s string) error {
	switch s {
	case "", KeyModePassthrough, KeyModeDecrypt:
		return nil
	}
	return errkind.Field(errkind.Invalid, "invalid_value", "key_mode", 0,
		fmt.Sprintf("key_mode must be %q or %q", KeyModePassthrough, KeyModeDecrypt))
}

// validateSourceURL ensures the URL is given, is well-formed and uses http or
// https only. This prevents SSRF via file://, ftp://, or internal metadata
// endpoints. The field carries the HLS playlist URL for HLS channels too.
func validateSourceURL(rawURL string) error {
	if strings.TrimSpace(rawURL) == "" {
		return errkind.Field(errkind.Invalid, "required", "source_url", 0,
			"source_url: source_url is required")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return errkind.Field(errkind.Invalid, "invalid_url", "source_url", 0,
			"source_url: invalid URL: "+err.Error())
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errkind.Field(errkind.Invalid, "unsupported_scheme", "source_url", 0,
			"source_url: source_url must use http or https scheme")
	}
	if u.Host == "" {
		return errkind.Field(errkind.Invalid, "missing_host", "source_url", 0,
			"source_url: source_url must include a host")
	}
	return nil
}
