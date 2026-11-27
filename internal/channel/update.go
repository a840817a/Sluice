package channel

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
	// Sizes the segment ring buffer, which is allocated once per
	// representation and cannot be resized in place. A VOD channel's index is
	// already unbounded, so it cannot shrink it. Compared through the
	// accessor: an absent value already means "keep", so a config that spells
	// it out is not an edit and must not cost a restart.
	{field: "keep_all_segments", operator: true,
		changed: func(old, next Config) bool { return old.KeepsAllSegments() != next.KeepsAllSegments() }},
	// Decides the whole shape of the runtime, in either mode. The admin API
	// never lets a client set this, but the manager itself does on transition.
	{field: "is_vod", inVOD: true,
		changed: func(old, next Config) bool { return old.IsVOD != next.IsVOD }},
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
