package channel

import gocfg "github.com/a840817a/sluice/internal/config"

// restartRule is one field a running channel cannot take without a
// stop/start cycle.
type restartRule struct {
	// field is the JSON name of the config field.
	field string
	// inVOD: changing it restarts a VOD channel too, not only an ingesting one.
	inVOD bool
	// operator: an operator can edit it. The others only the gateway sets.
	operator bool
	changed  func(old, next Config) bool
}

// restartRules lists every field that cannot be applied to a running channel.
//
// The rules are derived from what Start freezes into long-lived state: the
// ring buffer capacity, the choice of ingest driver, the key cache, and the
// source URL baked into the watcher. Everything else is either read per
// request by the HTTP handlers or, in the case of FetchHeaders, read through a
// provider that UpdateConfig can swap atomically.
//
// Restarting is not free — it re-scans the channel's segments from disk and
// resets the HLS media sequence — so a field belongs here only when
// hot-applying it would actually produce wrong behaviour.
//
// A VOD channel has no ingest goroutines at all: Start returns early once the
// index is rebuilt. Nothing is watching an origin, so the fields that only
// ever configure ingest are inert and safe to swap there. They still matter
// for the *next* start, which is exactly what the store already records.
//
// The inVOD fields must stay a subset of the live ones. Mode can change
// between the check and the swap, and that is only harmless while relaxing is
// strictly monotonic — a field hot in live but restarting in VOD would be a
// real bug.
var restartRules = []restartRule{
	// Selects the ingest driver, the processor's publish mode. Wrong for a VOD
	// channel too: the segments already on disk were stored under the old
	// policy, so reinterpreting them live would break playback. Compared
	// through IsHLS, so an empty source type and "dash" are no edit.
	{field: "source_type", inVOD: true, operator: true,
		changed: func(old, next Config) bool { return old.IsHLS() != next.IsHLS() }},
	// key_mode is absent on purpose: it is set at creation and
	// mergedOperatorConfig keeps the stored value, so an edit can never change
	// it.

	// Frozen into the watcher at construction.
	{field: "source_url", operator: true,
		changed: func(old, next Config) bool { return old.SourceURL != next.SourceURL }},
	// The three history fields decide the index's retention (the ring
	// buffer's capacity, allocated once per representation, and whether
	// expired files go) and how the channel serves, all frozen at start. A
	// VOD channel's index is already unbounded, so none of them restarts it.
	// Each is compared parsed, so "60m" and "1h", and "" and "0", are no edit
	// and cost no restart.
	{field: "history", operator: true,
		changed: func(old, next Config) bool { return old.History != next.History }},
	{field: "history_max_age", operator: true,
		changed: func(old, next Config) bool {
			o, n, ok := parsedHistory(old, next)
			if !ok {
				return old.HistoryMaxAge != next.HistoryMaxAge
			}
			return o.MaxAgeDuration != n.MaxAgeDuration
		}},
	{field: "history_max_bytes", operator: true,
		changed: func(old, next Config) bool {
			o, n, ok := parsedHistory(old, next)
			if !ok {
				return old.HistoryMaxBytes != next.HistoryMaxBytes
			}
			return o.MaxBytesValue != n.MaxBytesValue
		}},
	// Decides the whole shape of the runtime, in either mode. The admin API
	// never lets a client set this, but the manager itself does on transition.
	{field: "is_vod", inVOD: true,
		changed: func(old, next Config) bool { return old.IsVOD != next.IsVOD }},
}

// inheritedSpelledOut is c with an inherited history written out as the
// gateway default def it resolves to, so that the restart rules compare what
// the channel runs under: moving from inherit to an explicit value equal to
// the default changes nothing the runtime froze, and costs no restart.
func inheritedSpelledOut(c Config, def gocfg.HistoryConfig) Config {
	if c.History != "" {
		return c
	}
	c.History, c.HistoryMaxAge, c.HistoryMaxBytes = string(def.History), def.MaxAge, def.MaxBytes
	return c
}

// parsedHistory parses the history fields of both configs. ok is false when
// either does not parse (a stored config a validated edit never makes), and
// the caller then compares the spellings.
func parsedHistory(old, next Config) (o, n gocfg.HistoryConfig, ok bool) {
	o, errOld := gocfg.ParseHistory("", old.historyConfig())
	n, errNext := gocfg.ParseHistory("", next.historyConfig())
	return o, n, errOld == nil && errNext == nil
}

// applies reports whether r restarts a channel in mode.
func (r restartRule) applies(mode ChannelMode) bool { return r.inVOD || mode != ModeVOD }

// restartRequired reports which changed fields between old and next cannot be
// applied to a running channel in mode, and therefore force a stop/start
// cycle. An empty result means the edit can be applied hot, with no
// interruption to ingest or playback.
func restartRequired(old, next Config, mode ChannelMode) []string {
	var out []string
	for _, r := range restartRules {
		if r.applies(mode) && r.changed(old, next) {
			out = append(out, r.field)
		}
	}
	return out
}

// restartFields lists the fields an operator can edit that would restart a
// channel running in mode.
func restartFields(mode ChannelMode) []string {
	var out []string
	for _, r := range restartRules {
		if r.operator && r.applies(mode) {
			out = append(out, r.field)
		}
	}
	return out
}
