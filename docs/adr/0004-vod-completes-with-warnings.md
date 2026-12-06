# The VOD transition completes with warnings when an artifact fails

When a required artifact of the VOD transition fails to be written (a key checkpoint, `manifest.mpd`, a sidecar record for one segment), the channel still becomes VOD and the failure is reported in `vod_warnings`, aggregated per directory. Only two failures put the channel in VOD failed, and both can be retried: the VOD index cannot be rebuilt from disk, and a DASH VOD that is restarted or retried cannot read the origin MPD its transition saved (ADR-0012). We chose this over failing the whole transition because a single missing segment record or an unreachable key server would otherwise make an otherwise playable asset unavailable, with nothing an operator could do but restart.

## Consequences

- Amended 2026-12-06: the second cause of VOD failed came with ADR-0012; before it, only a failed rebuild counted.
- `vod_warnings` are kept in two groups, each replaced whole when recorded: the transition's own steps (the media and key checkpoints, the persisted state, a restore that could not read the origin MPD), and the DASH manifests saved (periods left out, files not written). A VOD is republished after withheld segments are fetched or an AdaptationSet is converted, and each republication records the manifest group again, so a later success clears an earlier failure. A republication never puts a VOD in VOD failed.
