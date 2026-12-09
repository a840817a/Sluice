# A live channel's history is limited per Representation, by prefix, from what is on disk

A channel could keep everything or only its live window, and the window deleted nothing unless `store.cleanup` was `on_expire`. An operator who wanted a week of DVR, or a ceiling on one channel's disk use, had no setting for it. As of 2026-12-09 `history` says how much of a channel's past stays: `all` (default), `limited` (needs `history_max_age` and/or `history_max_bytes`) or `window`. The same three keys under `store` are the gateway default, and a channel with no `history` inherits the whole block, never a mix: a channel that sets a mode owns its limits. One setting replaces the per-channel keep-all boolean because a limit means nothing under two of the three modes, and a boolean plus two limits could say contradictory things; a limit under another mode is rejected. The boolean is gone with no alias (ADR-0012): a stored copy of it is ignored, and the channel store logs one warning per channel that still has it, so a channel that said `false` now keeps everything.

## What a trim deletes

The trimmer (`internal/channel/history.go`, rule in `historycut.go`) runs once a minute in each Live runtime of a `limited` channel, and has its own narrow owner beside the mode machine and the low-space hold, as ADR-0015 asks. It deletes per Representation, a prefix by segment number, so it never opens a hole in the middle. It reads what is on disk: the index's segments, plus segment files of a held Representation that the index lacks, which join as untimed.

Age is media time, not one time shared by all tracks. A segment is old when the media newer than it in its own track, its newer periods' reference track included, sums to `history_max_age`. Segment timestamps rewind and jump (an origin that restarts numbering, a lagging audio rendition, text on another epoch), and a cut on a shared time axis deleted the newest media of a lagging track in review. The byte rule is built the same way: no track is cut deeper, in its own media time, than the period's reference track. A segment counts for its duration clamped to between 0 and four times its track's typical (lower median) segment duration: after a restart an fMP4 segment ends where the next one starts, so a jump of the clock between them would count as media, and a rewind as negative media that turned the limit off. A rewind so costs nothing, and a jump at most one clamp of media.

Beyond that clamp, the rule keeps more, never less, when its input is odd: only the operator's two limits raise a cut, and every other term lowers it. Those terms are the live window (a track's newest `window.depth` plus `window.safe_edge_buffer` of media is never cut), each track's own depth, the stop of a byte-rule run at a rewind, and a guard on file modification time. A file modified less than `max(history_max_age, window span)` ago stops the prefix (the byte rule: the window span), so files copied in or restored keep until they age. A modification time that is zero or unreadable counts as just modified.

Never trimmed: a channel that is not Live (Static ingesting, Transitioning, VOD, VOD failed), a DASH runtime that has not yet accepted an MPD, and the live window. A VOD is a fixed asset. Of the files, a trim deletes only segment files and, for a period it removes whole, `init.mp4`, `segments.jsonl`, `.tmp-*` files and then directories that are empty. So the channel's and each period's `origin.mpd`, `decrypt.json`, `keys.json`, `hls-source.json`, `exports/`, `manifest.mpd` and the local playlists stay.

## Listed and unlisted periods

A period the origin still lists (DASH: in the last MPD this runtime accepted; HLS: at or above the lowest period any variant still writes) keeps its init, its sidecar and its newest segment in each Representation. A period it no longer lists is removed whole once every Representation is trimmed out. Only a period whose newest segment file is older than that of the oldest listed period with files counts as no longer listed: a document from a lagging CDN edge may omit the current period, which would otherwise be trimmed as the oldest and removed whole. Any other omitted period is treated as listed and newest, and each Representation keeps the larger of what that order and the listing's own order keep, so a period's fresh files cannot cost the listed periods either. With no listed period holding files, every period counts as listed. The newest segment stays because a restart would otherwise take the Representation for new: `readHoldings` in `internal/dashingest/plan.go` skips a Representation with no held segment, so `wants` fetches again every segment the MPD still lists for it, and `RebuildFromDisk` skips a Representation with no segment, so it would be missing from the rebuilt index.

## The byte rule and the disk figure

`history_max_bytes` acts on the channel's `disk.data_bytes` less the decrypt conversion's staging directory: the last walk's figure, moved by every segment written and removed since. Every deletion of a segment reports its size lost, so passes in a row at the limit each cut only what was stored in between and ask for no walk. A walk sets the figure it found, less the bytes reported lost while it measured: each such file was counted by it (exact) or already gone (low, which keeps more), so an age rule deleting during every walk of a large store does not stop the byte rule. A figure for which a walk was requested during or after the walk (something changed behind the meters, such as the conversion's swap) is `Overlapped`; the byte rule does not act on it, nor before a first walk, and asks for one walk then. A new trimmer starts by asking for one, since the rebuild that started its runtime removes temp files without reporting them. The age rule does not wait. If the excess lies inside the live window the trimmer deletes all it may and the channel is `over_limit`.

## No coupling with the low-space hold

ADR-0016's hold gates the fetch pool only, and low space never deletes. The trimmer does not read the hold and the hold does not read the trimmer. A byte limit is a limit on what the channel stores, not on free space.

## The restart surplus under `window`

A `window` channel under `store.cleanup: on_expire` rebuilds into a ring of 120 segments per Representation, and used to throw away what the ring evicted without deleting its file, so files beyond the ring stayed for good. The rebuild now collects them, and the first segment the restarted channel stores reports them for deletion through the same path as any expired segment, with each file counted as lost. This is the one change of existing behaviour: a channel that ran under `all` or with cleanup off, then restarts as `window` with `on_expire`, deletes its old surplus. `.tmp-*` files a killed write left in a Representation directory are removed at the same rebuild.

## Considered and rejected

- Hot-applied limits. The index's retention is frozen when a runtime starts, so any change of the three fields restarts the channel, as the old boolean did. The values are compared parsed, so `60m` and `1h`, or inherit and an explicit copy of the default, cost no restart, and a VOD is not restarted at all.
- Age by file modification time alone. It says when a file was written, not how much media lies after it: a copy looks young and a slow origin's file looks old. It stays as a guard only.
- Shortening the DASH time-shift depth to the limit. A `limited` channel is served like an `all` one (24 hours; HLS lists everything stored). The manifest lists only stored segments, and a player parked before the first one meets a 404, as under `on_expire`.

## Consequences

- A limit shorter than the live window span acts as the window; the trimmer logs a warning at start.
- The first pass comes a minute after the runtime starts. A restart, and restoring a VOD to live, give a new runtime and a new trimmer, so restoring a `limited` channel deletes whatever lies past its limits.
- A gateway default of `limited` trims every inheriting channel at its next start.
- A step deletes at most 2000 files on the processor's goroutine, so ingest pauses for each step. A switch from `all` to `limited` on a large store is many steps.
- A trimmed segment does not come back: a restart does not fetch it again, and raising a limit restores nothing. A VOD made from a limited channel starts where the trim left it.
- `data_bytes` counts every file in the channel directory except Exports, so a channel can sit over a byte limit by what is not segments.

## Known limits

- A whole period's `init.mp4` goes in a step, but init preparation runs outside the processor's exclusive section, so a task in flight for a just-removed unlisted period can recreate its Representation directory; at worst a stray one-segment period that a later pass removes.
- A whole period whose steps were cut short (Stop between steps), or that the origin lists again mid-pass, can leave Representations with no segment; a restart's rebuild skips them, so their `init.mp4`, `segments.jsonl` and directories stay (a small leak), and `wants` fetches a re-listed one whole.
- HLS's lowest written period keeps entries for variants that ended or were dropped, so older periods stay listed for the rest of the run: they keep their init and newest segment.
- The trim cutoff of withheld records is not persisted: a crash between a trim and the registry's next write brings withheld records back with no cutoff until the next trim, so a VOD made before then fetches withheld segments before its start.
- A segment written while a walk measures and reported gained after the walk stored is counted twice until the next walk: at most one segment per running processor, which can make the byte rule delete that much more.
