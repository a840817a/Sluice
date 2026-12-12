package channel

// Channel status: what the manager reports about its configured channels.

import (
	"maps"
	"slices"
	"time"

	gocfg "github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/dashdecrypt"
	"github.com/a840817a/sluice/internal/diskusage"
	"github.com/a840817a/sluice/internal/export"
	"github.com/a840817a/sluice/internal/index"
)

// ChannelInfo is one configured channel: its stored configuration and what it
// is doing now.
type ChannelInfo struct {
	Config PublicConfig  `json:"config"`
	Status ChannelStatus `json:"status"`
	// RestartFields lists the fields an edit would restart the channel to
	// apply, in the mode it is running in. None when it is not running: an
	// edit then starts it anyway, unless the operator stopped it, when an edit
	// only stores the settings.
	RestartFields []string `json:"restart_fields,omitempty"`
}

// info is the ChannelInfo of a configured channel: rt's, or a stopped one
// when rt is nil. It is the only place a ChannelInfo is put together.
func (m *Manager) info(id string, cfg Config, rt *channelRuntime) ChannelInfo {
	st := ChannelStatus{ID: id, SourceURL: cfg.SourceURL, Running: false}
	if rt != nil {
		st = buildStatus(rt)
		st.IngestHold = m.ingestHold(rt)
	}
	st.Stopped = !cfg.Enabled
	st.Export = m.latestExport(id)
	if f, ok := m.usage.Figures(id); ok {
		st.Disk = &DiskStats{DataBytes: f.Data, ExportBytes: f.Export}
	}
	if rt != nil && !cfg.IsVOD {
		st.History = historyStatus(rt.history)
		if rt.trimmer != nil {
			st.History.addCounters(rt.trimmer.counters())
		}
	} else {
		// A VOD takes its stored setting, which an edit changes without a
		// restart; a stopped channel has no runtime to ask.
		st.History = historyStatus(resolveHistory(m.gwCfg, cfg))
	}
	st.Actions = allowedActions(cfg, rt, m.exports.Busy(id))
	// The defaults are filled in for the reader only: a stored config that
	// leaves them out stays as it is in the store.
	info := ChannelInfo{Config: cfg.withDefaults().Public(), Status: st}
	if rt != nil {
		info.RestartFields = restartFields(rt.Mode())
	}
	return info
}

// Channels returns every configured channel, running or not, keyed by ID.
func (m *Manager) Channels() map[string]ChannelInfo {
	stored := m.store.List()
	m.mu.RLock()
	running := make(map[string]*channelRuntime, len(m.runtimes))
	for id, rt := range m.runtimes {
		running[id] = rt
	}
	m.mu.RUnlock()

	out := make(map[string]ChannelInfo, len(stored))
	for id, cfg := range stored {
		out[id] = m.info(id, cfg, running[id])
	}
	return out
}

// channelIDs lists the configured channels.
func (m *Manager) channelIDs() []string {
	return slices.Collect(maps.Keys(m.store.List()))
}

// HistoryDefault is the gateway's store history block, which a channel that
// sets no history of its own inherits. An unset mode reads as all.
func (m *Manager) HistoryDefault() gocfg.HistoryConfig {
	return resolveHistory(m.gwCfg, Config{})
}

// Cleanup is the gateway's store.cleanup: whether segments that fall out of the
// live window are deleted (on_expire) or kept. An unset value reads as
// disabled, as a loaded config does.
func (m *Manager) Cleanup() gocfg.CleanupMode {
	if m.gwCfg.Store.Cleanup == "" {
		return gocfg.CleanupDisabled
	}
	return m.gwCfg.Store.Cleanup
}

// DiskUsage reports what the data dir's directories hold and how much room the
// filesystem under it has left.
func (m *Manager) DiskUsage() diskusage.Report { return m.usage.Report() }

// SetSpaceFunc replaces how the manager reads the filesystem's free and total
// bytes; tests use it to inject a size, or that the size is unknown.
func (m *Manager) SetSpaceFunc(space diskusage.SpaceFunc) { m.usage.SetSpace(space) }

// RefreshSpace reads the filesystem's space now. The background reading does
// it every 30 seconds; tests use it to drive the low-space hold after
// SetSpaceFunc says what the space is.
func (m *Manager) RefreshSpace() { m.usage.RefreshSpace() }

// hasChannel reports whether a channel with this ID is configured, running or
// not, without building its status.
func (m *Manager) hasChannel(id string) bool {
	_, ok := m.store.Get(id)
	return ok
}

// Channel returns one configured channel, running or not, and false if no
// channel has that ID. It builds only that channel's status, so a
// single-channel request does not pay for every other channel's per-track
// breakdown.
func (m *Manager) Channel(id string) (ChannelInfo, bool) {
	cfg, ok := m.store.Get(id)
	if !ok {
		return ChannelInfo{}, false
	}
	return m.info(id, cfg, m.running(id)), true
}

// ChannelStatus is a JSON-serialisable snapshot of a channel.
type ChannelStatus struct {
	ID        string `json:"id"`
	SourceURL string `json:"source_url"`
	Running   bool   `json:"running"`
	// Stopped is the operator's stop: the channel's stored configuration says
	// it is not to run. A channel that is neither running nor stopped failed
	// to start.
	Stopped bool          `json:"stopped"`
	Mode    string        `json:"mode"`
	Periods []PeriodStats `json:"periods"`
	// Progress is what the channel has ingested since it was last started.
	// Absent for a channel that is not running.
	Progress *ProgressStats `json:"progress,omitempty"`
	// Tracks is the per-representation breakdown. Absent until the first segment
	// is indexed.
	Tracks []TrackStats `json:"tracks,omitempty"`
	// Source reports how close the origin is to being finished. A pointer so
	// a status with nothing to say serialises to the same keys it always had.
	Source *SourceStatus `json:"source_status,omitempty"`
	// VODWarnings lists what an operator should know about this channel's
	// VOD: restart-safety steps that failed while it completed, and where a
	// hole in its stored media ends playback short of what is stored.
	// Absent when there were none.
	VODWarnings []string `json:"vod_warnings,omitempty"`
	// DecryptWarnings says, for a DASH channel in key mode decrypt, what is
	// stored encrypted and why, and why the channel is not served as HLS.
	// Absent when there is nothing to say.
	DecryptWarnings []dashdecrypt.Warning `json:"decrypt_warnings,omitempty"`
	// Export is the channel's most recent Export in any state, ended ones
	// included, so a poll never misses how one finished. It is read from
	// memory and costs no disk access. Absent when there never was one.
	Export *export.Job `json:"export,omitempty"`
	// Disk is what the channel's directory holds, as the last walk and the
	// segments written and removed since measured it. Present for every
	// configured channel, whatever its mode; absent until the first walk of
	// its directory has finished.
	Disk *DiskStats `json:"disk,omitempty"`
	// IngestHold is present while the channel's ingest is held for want of
	// disk space: it fetches and stores nothing until free space recovers.
	// Its mode is unchanged. Absent otherwise, and for a channel that does not
	// ingest (VOD, Transitioning, VOD failed).
	IngestHold *IngestHold `json:"ingest_hold,omitempty"`
	// History is the history the channel runs under: its own setting, or the
	// gateway's default when it sets none. Present for every configured
	// channel, a VOD and a stopped one included.
	History *HistoryStatus `json:"history,omitempty"`
	// Actions is what the manager would accept for this channel now. Absent
	// when there is none (an export is running on a stopped channel), and on
	// a status that info did not put together.
	Actions []Action `json:"actions,omitempty"`
}

// HistoryStatus is a channel's resolved history. The limits are left out
// when unset. The trim fields are set only for a running channel whose
// history is limited, count from when its runtime started, and like the
// limits are left out while zero: nothing trimmed, not over the limit.
type HistoryStatus struct {
	Mode          string `json:"mode"`
	MaxAgeSeconds *int64 `json:"max_age_seconds,omitempty"`
	MaxBytes      *int64 `json:"max_bytes,omitempty"`
	// TrimmedFiles and TrimmedBytes are the segment files trimmed and the
	// bytes they held.
	TrimmedFiles int64 `json:"trimmed_files,omitempty"`
	TrimmedBytes int64 `json:"trimmed_bytes,omitempty"`
	// LastTrimmedAt is when a segment was last trimmed.
	LastTrimmedAt *time.Time `json:"last_trimmed_at,omitempty"`
	// OverLimit is whether the last measurement was over the byte limit by
	// more than the history outside the live window holds.
	OverLimit bool `json:"over_limit,omitempty"`
}

// addCounters sets the trim fields of s.
func (s *HistoryStatus) addCounters(c historyCounters) {
	s.TrimmedFiles, s.TrimmedBytes, s.OverLimit = c.files, c.bytes, c.overLimit
	if !c.last.IsZero() {
		last := c.last
		s.LastTrimmedAt = &last
	}
}

// historyStatus reports h. A byte limit past the int64 range is reported as
// the largest number JSON clients read exactly, not wrapped.
func historyStatus(h gocfg.HistoryConfig) *HistoryStatus {
	out := &HistoryStatus{Mode: string(h.History)}
	if h.MaxAgeDuration > 0 {
		// Whole seconds, rounded up: a limit under a second is still a limit.
		sec := int64(h.MaxAgeDuration / time.Second)
		if h.MaxAgeDuration%time.Second != 0 {
			sec++
		}
		out.MaxAgeSeconds = &sec
	}
	if h.MaxBytesValue > 0 {
		b := int64(min(h.MaxBytesValue, 1<<53-1))
		out.MaxBytes = &b
	}
	return out
}

// IngestHoldReasonLowDiskSpace is the reason of an IngestHold made by a low
// free space.
const IngestHoldReasonLowDiskSpace = "low_disk_space"

// IngestHold says that a channel's ingest is held and when it resumes.
type IngestHold struct {
	Reason string `json:"reason"`
	// Since is when the hold began.
	Since time.Time `json:"since"`
	// FreeBytes is the free space the data directory's filesystem had at the
	// last reading, and ResumeAtBytes what it must reach for the hold to end.
	FreeBytes     uint64 `json:"free_bytes"`
	ResumeAtBytes uint64 `json:"resume_at_bytes"`
}

// LowSpaceStatus is where the data directory's free space stands against the
// low-space levels. A level that is off reports 0.
type LowSpaceStatus struct {
	// State is "ok", "warn" (below the warn level) or "held" (below the stop
	// level, or not yet back to twice it).
	State         string `json:"state"`
	WarnBytes     uint64 `json:"warn_bytes"`
	StopBytes     uint64 `json:"stop_bytes"`
	ResumeAtBytes uint64 `json:"resume_at_bytes"`
	// Since is when State began; absent while it is ok.
	Since *time.Time `json:"since,omitempty"`
}

// LowSpace reports where the data directory's free space stands.
func (m *Manager) LowSpace() LowSpaceStatus {
	r := m.lowSpace.Report()
	out := LowSpaceStatus{State: r.State.String(), WarnBytes: r.WarnBytes, StopBytes: r.StopBytes, ResumeAtBytes: r.ResumeAtBytes}
	if !r.Since.IsZero() {
		out.Since = &r.Since
	}
	return out
}

// ingestHeld reports whether rt's ingest is held: the data directory is below
// its stop level and rt ingests. A channel in the VOD transition or in VOD
// is never held, so that the transition drains what it has admitted and a
// VOD's own fetches (fetchBack) are not stopped.
func (m *Manager) ingestHeld(rt *channelRuntime) bool {
	if !m.lowSpace.Held() {
		return false
	}
	mode := rt.Mode()
	return mode == ModeLive || mode == ModeStaticIngesting
}

// ingestHold is rt's IngestHold, or nil when its ingest is not held.
func (m *Manager) ingestHold(rt *channelRuntime) *IngestHold {
	if !m.ingestHeld(rt) {
		return nil
	}
	r := m.lowSpace.Report()
	if r.State != lowSpaceHeld {
		return nil
	}
	return &IngestHold{Reason: IngestHoldReasonLowDiskSpace, Since: r.Since, FreeBytes: r.Free, ResumeAtBytes: r.ResumeAtBytes}
}

// DiskStats is what one directory under the data dir holds: the Exports'
// files, and everything else.
type DiskStats struct {
	DataBytes   int64 `json:"data_bytes"`
	ExportBytes int64 `json:"export_bytes"`
}

// SourceStatus reports the origin's end-of-stream signal, which is what
// decides when a channel transitions to VOD: the MPD's presentation type for
// DASH, and the EXT-X-ENDLIST count across poll targets for HLS.
type SourceStatus struct {
	OriginType   string `json:"origin_type,omitempty"`   // DASH: "dynamic" | "static"
	EndedTargets int    `json:"ended_targets,omitempty"` // HLS: playlists that reached ENDLIST
	PollTargets  int    `json:"poll_targets,omitempty"`  // HLS: playlists being polled
}

// PeriodStats summarises one period's segment counts.
type PeriodStats struct {
	PeriodID  string `json:"period_id"`
	Published int    `json:"published"`
	Committed int    `json:"committed"`
	Expired   int    `json:"expired"`
}

// storedSegments counts the segments an index already tracks, in any status.
//
// It is the count of what is on disk right now, not a denominator for a download
// bar: the ring buffer only grows when a segment is committed, so it always
// equals the number already stored.
func storedSegments(ci *index.ChannelIndex) uint64 {
	var n uint64
	ci.ForEachRep(func(_ index.RepRef, rep *index.RepresentationState) {
		p, c, e := rep.StatusCounts()
		n += uint64(p + c + e)
	})
	return n
}

// sourceStatus reports what the channel's source knows about the origin
// ending, or nil when it knows nothing yet.
func sourceStatus(rt *channelRuntime) *SourceStatus {
	return rt.Source.Status()
}

func buildStatus(rt *channelRuntime) ChannelStatus {
	// One read for the whole status: the reported mode and the index the counts
	// come from must describe the same instant, or an operator sees "live" over
	// full-history numbers during a transition.
	sv := rt.Serving()

	s := ChannelStatus{
		ID:        rt.ID,
		SourceURL: sv.Config.SourceURL,
		Running:   true,
		Mode:      sv.Mode.String(),
		Source:    sourceStatus(rt),
	}
	ci := sv.Index
	// Layout includes a period with no AdaptationSets yet — serving a manifest
	// creates period state before any segment commits — which is reported
	// with zero counts.
	stats := make(map[string]*PeriodStats)
	for _, pl := range ci.Layout() {
		ps := &PeriodStats{PeriodID: pl.ID}
		for _, as := range pl.AdaptationSets {
			for _, rep := range as.Reps {
				ps.Published += rep.Published
				ps.Committed += rep.Committed
				ps.Expired += rep.Expired
			}
		}
		stats[pl.ID] = ps
	}

	ids := make([]string, 0, len(stats))
	for pid := range stats {
		ids = append(ids, pid)
	}
	for _, pid := range index.OrderPeriodIDs(ids, sv.PeriodDocOrder()) {
		s.Periods = append(s.Periods, *stats[pid])
	}

	s.Progress = buildProgress(rt)
	s.Tracks = buildTracks(sv, ci)
	s.VODWarnings = rt.vod.warnings()
	if rt.decrypt != nil {
		s.DecryptWarnings = rt.decrypt.Warnings(sv.ParsedMPD, sv.Tracks.ServesHLS)
	}
	return s
}
