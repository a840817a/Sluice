package channel

// Adding content keys to a stored channel.

import (
	"context"
	"fmt"

	"github.com/a840817a/sluice/internal/errkind"
)

// AddContentKeys appends "kid:key" pairs to a DASH decrypt channel and returns
// the KIDs added. It is all or nothing: a KID the channel already holds fails
// the whole request with a key_exists error naming its item and stores nothing. The running
// channel picks the keys up without a restart: AdaptationSets decided from now
// on can use them, the conversion goroutine converts those already stored
// encrypted that the keys complete, and a representation whose init was
// refused, or whose segments were dropped, for want of one of them is offered
// again (dashdecrypt.Registry.AddKeys, Watcher.Rediscover). A live origin's
// next poll does so; a static one is enumerated once more while the channel
// still ingests. A VOD fetches once each segment it withheld whose keys are
// now all held and publishes them (fetchBack), and so does one that is
// still to finish its VOD transition, once it has. A stopped channel is not
// started: its next start fetches them, by ingesting again or, in VOD, as
// above.
func (m *Manager) AddContentKeys(ctx context.Context, id string, keys []string) ([]string, error) {
	op, err := m.admit(id, opEdit)
	if err != nil {
		return nil, err
	}
	defer op.end()

	cfg, ok := m.store.Get(id)
	if !ok {
		return nil, ErrChannelNotFound
	}
	if !cfg.IsDASHDecrypt() {
		return nil, ErrKeysNotApplicable
	}
	if len(keys) == 0 {
		return nil, errkind.Field(errkind.Invalid, "required", "content_keys", 0, "invalid content keys: no keys given")
	}
	parsed, err := parseContentKeys(keys)
	if err != nil {
		return nil, fmt.Errorf("invalid content keys: %w", err)
	}

	m.mu.RLock()
	rt := m.runtimes[id]
	m.mu.RUnlock()
	if rt != nil {
		rt.configMu.Lock()
		defer rt.configMu.Unlock()
	}

	var dup string
	var dupItem int
	var damaged error
	merged, err := m.store.Update(id, func(c *Config) {
		have, err := c.ContentKeySet()
		if err != nil {
			damaged = err
			return
		}
		for i, k := range parsed {
			if _, ok := have[k.KID]; ok {
				dup, dupItem = k.KID.String(), i+1
				return
			}
		}
		for _, k := range parsed {
			c.ContentKeys = append(c.ContentKeys, k.Format())
		}
	})
	if err != nil {
		return nil, fmt.Errorf("store error: %w", err)
	}
	if damaged != nil {
		return nil, fmt.Errorf("stored content keys unreadable: %w", damaged)
	}
	if dup != "" {
		return nil, errkind.Field(errkind.Conflict, "key_exists", "content_keys", dupItem,
			"content key already exists: KID "+dup)
	}

	added := make([]string, len(parsed))
	for i, k := range parsed {
		added[i] = k.KID.String()
	}
	if rt != nil {
		rt.setConfig(merged)
		if rt.decrypt != nil {
			// A channel that still ingests offers its watcher the
			// representations the keys unblock; a VOD fetches them back
			// through the registry's refetch (launchDecrypt).
			var reoffer func(repKeys []string)
			if rt.watcher != nil {
				reoffer = rt.watcher.Rediscover
			}
			rt.decrypt.AddKeys(parsed, reoffer)
		}
	}
	return added, nil
}
