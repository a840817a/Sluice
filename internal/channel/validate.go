package channel

import (
	"errors"
	"fmt"
	"net/url"

	"github.com/a840817a/sluice/internal/cenc"
)

// Validate runs the checks every write path applies to a channel config.
//
// These are domain invariants, not HTTP concerns: what counts as a usable
// source type, key mode, or source URL is a property of a channel, and the
// admin API is only one caller.
func (c Config) Validate() error {
	if err := c.ValidateUpdate(); err != nil {
		return err
	}
	return c.validateContentKeys()
}

// ValidateUpdate is Validate without the content key rules. An edit never
// carries key material (the stored keys are kept), so those rules apply to
// creation and to the stored config, not to the request.
func (c Config) ValidateUpdate() error {
	if err := validateSourceURL(c.SourceURL); err != nil {
		return fmt.Errorf("source_url: %w", err)
	}
	if err := validateSourceType(c.SourceType); err != nil {
		return err
	}
	return validateKeyMode(c.KeyMode)
}

// validateContentKeys checks how key_mode, source_type and content_keys fit
// together: keys belong to DASH channels in decrypt mode, which need at least
// one, and each KID may appear once.
func (c Config) validateContentKeys() error {
	if !c.IsDASHDecrypt() {
		if len(c.ContentKeys) > 0 {
			return errors.New("content_keys are only allowed for a dash source with key_mode decrypt")
		}
		return nil
	}
	if len(c.ContentKeys) == 0 {
		return errors.New("content_keys: a dash source with key_mode decrypt needs at least one key")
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

// parseContentKeys parses "kid:key" strings, rejecting a KID given twice. The
// errors never contain key digits.
func parseContentKeys(keys []string) ([]cenc.Key, error) {
	out := make([]cenc.Key, 0, len(keys))
	seen := make(map[cenc.KID]bool, len(keys))
	for i, s := range keys {
		k, err := cenc.ParseKey(s)
		if err != nil {
			return nil, fmt.Errorf("content_keys[%d]: %w", i, err)
		}
		if seen[k.KID] {
			return nil, fmt.Errorf("content_keys[%d]: duplicate KID %s", i, k.KID)
		}
		seen[k.KID] = true
		out = append(out, k)
	}
	return out, nil
}

// validateSourceType ensures the channel's source protocol is one we support.
// An empty value keeps the historical DASH default so configs written before
// HLS support remain valid.
func validateSourceType(s string) error {
	switch s {
	case "", SourceDASH, SourceHLS:
		return nil
	}
	return fmt.Errorf("source_type must be %q or %q", SourceDASH, SourceHLS)
}

// validateKeyMode ensures the key mode is one we support. Empty
// means passthrough, which is the safe default: it keeps origin protection.
func validateKeyMode(s string) error {
	switch s {
	case "", KeyModePassthrough, KeyModeDecrypt:
		return nil
	}
	return fmt.Errorf("key_mode must be %q or %q", KeyModePassthrough, KeyModeDecrypt)
}

// validateSourceURL ensures the URL is well-formed and uses http or https only.
// This prevents SSRF via file://, ftp://, or internal metadata endpoints.
// The field carries the HLS playlist URL for HLS channels too.
func validateSourceURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("source_url must use http or https scheme")
	}
	if u.Host == "" {
		return fmt.Errorf("source_url must include a host")
	}
	return nil
}
