package channel

// Operator configuration changes, coordinated with the channel lifecycle.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"

	"github.com/a840817a/sluice/internal/export"
	"github.com/a840817a/sluice/internal/store"
)

// validChannelID is the shape of every channel ID the manager accepts. The ID
// is the first directory under the data directory and appears in every URL
// the channel serves, so it is kept to characters that are safe in both.
var validChannelID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// ValidChannelID reports whether id is a channel ID the manager accepts.
func ValidChannelID(id string) bool { return validChannelID.MatchString(id) }

// UpdateResult describes the lifecycle work UpdateConfig performed.
type UpdateResult struct {
	Restarted     bool
	RestartFields []string
}

// mergedOperatorConfig replaces the fields an operator owns while retaining
// gateway-owned IsVOD at the instant Store.Update commits. RestoreToLive is
// the sole operation allowed to force IsVOD back to false.
//
// KeyMode and ContentKeys are not an edit's to change: the mode is fixed at
// creation and keys are only ever added through AddContentKeys.
func mergedOperatorConfig(requested, current Config, restoreLive bool) Config {
	next := cloneConfig(requested)
	next.Enabled = true
	next.KeyMode = current.KeyMode
	next.ContentKeys = slices.Clone(current.ContentKeys)
	if !restoreLive {
		next.IsVOD = current.IsVOD
	}
	return next
}

// restartWithConfig stops, joins, then re-reads and persists the configuration
// before starting. Stop may join a VOD transition, so reading before Stop
// would allow an old IsVOD=false snapshot to overwrite its completed state.
// id's operation lock must be held.
func (m *Manager) restartWithConfig(ctx context.Context, id string, requested Config, restoreLive bool) error {
	_ = m.stop(id)
	oldCfg, ok := m.store.Get(id)
	if !ok {
		return ErrChannelNotFound
	}

	merged, err := m.store.Update(id, func(current *Config) {
		*current = mergedOperatorConfig(requested, *current, restoreLive)
	})
	if err != nil {
		if oldCfg.Enabled {
			if _, rollbackErr := m.start(ctx, id, oldCfg); rollbackErr != nil {
				return fmt.Errorf("store error: %w; rollback start error: %w", err, rollbackErr)
			}
		}
		return fmt.Errorf("store error: %w", err)
	}
	if _, err := m.start(ctx, id, merged); err != nil {
		rollbackErr := m.store.Put(id, oldCfg)
		var rollbackStartErr error
		if oldCfg.Enabled {
			_, rollbackStartErr = m.start(ctx, id, oldCfg)
		}
		if rollbackErr != nil || rollbackStartErr != nil {
			return fmt.Errorf("start error: %w; rollback error: %w", err, errors.Join(rollbackErr, rollbackStartErr))
		}
		return fmt.Errorf("start error: %w", err)
	}
	return nil
}

// RestoreToLive brings a channel that has transitioned to VOD back to live
// ingest: it clears IsVOD, restarts the channel, and marks it so the automatic
// VOD transition does not immediately undo the restore.
//
// The restore itself touches nothing on disk. The segments recorded so far
// stay where they are and the live index rebuilds from them, so a channel
// whose history is all resumes with its whole history intact. One whose
// history is window comes back with only a window's worth of it, and under
// store.cleanup: on_expire deletes the rest at its first segment. One whose
// history is limited is trimmed to its limits again. That is the operator's
// call to make; the admin UI warns before asking for it.
func (m *Manager) RestoreToLive(ctx context.Context, id string) error {
	op, err := m.admit(id, opRestart)
	if err != nil {
		return err
	}
	defer op.end()
	cfg, ok := m.store.Get(id)
	if !ok {
		return ErrChannelNotFound
	}
	if !cfg.IsVOD {
		return fmt.Errorf("%w: channel %q is not VOD", ErrWrongMode, id)
	}

	next := cfg
	next.IsVOD = false

	m.mu.Lock()
	m.suppressVOD[id] = true
	m.mu.Unlock()

	if err := m.restartWithConfig(ctx, id, next, true); err != nil {
		// The rollback restarted the channel as VOD, which never consults the
		// mark — but leaving it set would suppress the transition of whatever
		// starts this channel next.
		m.mu.Lock()
		delete(m.suppressVOD, id)
		m.mu.Unlock()
		return err
	}
	slog.Info("channel restored to live", "id", id)
	return nil
}

// UpdateConfig commits an operator edit and applies it without interruption
// when possible. It is the sole owner of the persist/apply/restart protocol.
// requested is what the operator sent; intake judges it against the stored
// config, so an unknown channel is ErrChannelNotFound whatever it says.
func (m *Manager) UpdateConfig(ctx context.Context, id string, requested Config) (UpdateResult, error) {
	op, err := m.admit(id, opEdit)
	if err != nil {
		return UpdateResult{}, err
	}
	defer op.end()

	stored, ok := m.store.Get(id)
	if !ok {
		return UpdateResult{}, ErrChannelNotFound
	}
	requested, err = intakeEdit(requested, stored)
	if err != nil {
		return UpdateResult{}, err
	}

	m.mu.RLock()
	rt, ok := m.runtimes[id]
	m.mu.RUnlock()
	if !ok {
		if !stored.Enabled {
			return UpdateResult{}, m.updateStopped(id, requested)
		}
		if err := op.escalate(opRestart); err != nil {
			return UpdateResult{}, err
		}
		err := m.restartWithConfig(ctx, id, requested, false)
		return UpdateResult{Restarted: true}, err
	}

	rt.configMu.Lock()
	oldCfg, exists := m.store.Get(id)
	if !exists {
		rt.configMu.Unlock()
		return UpdateResult{}, ErrChannelNotFound
	}
	next := mergedOperatorConfig(requested, oldCfg, false)
	def := m.HistoryDefault()
	blockers := restartRequired(inheritedSpelledOut(rt.Config(), def), inheritedSpelledOut(next, def), rt.Mode())
	if len(blockers) > 0 {
		rt.configMu.Unlock()
		if err := op.escalate(opRestart); err != nil {
			return UpdateResult{}, err
		}
		err := m.restartWithConfig(ctx, id, requested, false)
		return UpdateResult{Restarted: true, RestartFields: blockers}, err
	}

	merged, err := m.store.Update(id, func(current *Config) {
		*current = mergedOperatorConfig(requested, *current, false)
	})
	if err != nil {
		rt.configMu.Unlock()
		return UpdateResult{}, fmt.Errorf("store error: %w", err)
	}
	// Persist first. A failed write therefore cannot leave a runtime carrying a
	// configuration that will disappear at the next gateway restart.
	rt.headers.Store(HeaderMap(merged.FetchHeaders))
	rt.setConfig(merged)
	rt.configMu.Unlock()
	slog.Info("channel config hot-applied", "id", id)
	return UpdateResult{}, nil
}

// updateStopped stores an edit of a channel the operator stopped. It starts
// nothing and leaves the channel stopped: starting it again is Restart's.
// id's operation lock must be held.
func (m *Manager) updateStopped(id string, requested Config) error {
	if _, err := m.store.Update(id, func(current *Config) {
		*current = mergedOperatorConfig(requested, *current, false)
		current.Enabled = false
	}); err != nil {
		return fmt.Errorf("store error: %w", err)
	}
	slog.Info("stopped channel's config stored", "id", id)
	return nil
}

// Create persists and starts a new channel as one lifecycle operation. The
// ID must satisfy ValidChannelID. req is what the operator sent: intake fills
// in the defaults and ignores the fields the gateway owns.
func (m *Manager) Create(ctx context.Context, id string, req Config) error {
	if !ValidChannelID(id) {
		return ErrInvalidChannelID
	}
	cfg, err := intakeCreate(req)
	if err != nil {
		return err
	}
	op, err := m.admit(id, opStart)
	if err != nil {
		return err
	}
	defer op.end()
	if _, ok := m.store.Get(id); ok {
		return ErrChannelExists
	}
	if err := m.store.Put(id, cfg); err != nil {
		return fmt.Errorf("store error: %w", err)
	}
	m.usage.Request(id)
	if _, err := m.start(ctx, id, cfg); err != nil {
		return fmt.Errorf("start error: %w", err)
	}
	return nil
}

// Restart stops and starts a channel from the configuration current at the
// end of Stop. That read includes any VOD transition Stop had to join.
//
// It is also how a stopped channel starts. The operator's intent that the
// channel run is stored before the start, so a start that fails still leaves
// a channel enabled but not running, and a start that works survives a
// gateway restart.
func (m *Manager) Restart(ctx context.Context, id string) error {
	op, err := m.admit(id, opRestart)
	if err != nil {
		return err
	}
	defer op.end()
	if _, ok := m.store.Get(id); !ok {
		return ErrChannelNotFound
	}
	_ = m.stop(id)
	cfg, ok := m.store.Get(id)
	if !ok {
		return ErrChannelNotFound
	}
	if !cfg.Enabled {
		var err error
		if cfg, err = m.store.Update(id, func(c *Config) { c.Enabled = true }); err != nil {
			return fmt.Errorf("store error: %w", err)
		}
	}
	if _, err := m.start(ctx, id, cfg); err != nil {
		return fmt.Errorf("start error: %w", err)
	}
	return nil
}

// DeleteOptions are the choices an operator makes when deleting a channel.
type DeleteOptions struct {
	// PurgeData also removes the channel's directory under the data dir:
	// its segments, indexes, VOD artifacts and keys. Exports are kept; they
	// outlive the channel and are deleted one by one.
	PurgeData bool
}

// Delete stops a channel before removing its configuration. Its data stays on
// disk unless opts.PurgeData is set, and a channel created later under the
// same ID resumes from whatever stayed.
func (m *Manager) Delete(id string, opts DeleteOptions) error {
	op, err := m.admit(id, opDelete)
	if err != nil {
		return err
	}
	defer op.end()
	if _, ok := m.store.Get(id); !ok {
		return ErrChannelNotFound
	}
	// admit cancelled the channel's Exports; the files of finished ones stay
	// as the snapshots they are. Stop joins the one that is running.
	_ = m.stop(id)
	if err := m.store.Delete(id); err != nil {
		return fmt.Errorf("store error: %w", err)
	}
	// Whatever stays of the directory is a leftover now, however Delete ends.
	defer m.usage.ChannelDeleted(id)
	// A channel created under this ID later is a new channel: it is not held
	// to the target durations this one advertised.
	m.presentations.ForgetChannel(id)
	// Nor does it inherit these Exports as its latest.
	if err := m.exports.Detach(id); err != nil {
		slog.Warn("could not mark a deleted channel's exports", "channel", id, "err", err)
	}
	if opts.PurgeData {
		// Still under the operation lock, so a Create of the same ID waits
		// until the directory is gone and cannot resume from half of it.
		if err := purgeChannelData(store.ChannelDir(m.gwCfg.Store.DataDir, id)); err != nil {
			return fmt.Errorf("%w: %w", ErrPurgeIncomplete, err)
		}
	}
	return nil
}

// purgeChannelData removes everything in a channel's directory except its
// Exports. Stop has joined every goroutine that writes there; the Export
// runner, which may still be recording a canceled job, writes only inside
// the kept directory.
func purgeChannelData(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var errs []error
	kept := false
	for _, e := range entries {
		if e.Name() == export.DirName && e.IsDir() {
			kept = true
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	if kept {
		return nil
	}
	// Leave no empty directory behind when there were no Exports to keep.
	if err := os.Remove(dir); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
