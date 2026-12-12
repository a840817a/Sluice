# Sluice

A gateway that ingests DASH and HLS streams from an origin, stores their segments, and serves them back to players as live streams and, once ingest finishes, as VOD.

## Channels and sources

**Channel**:
One stream the gateway ingests from a single source and serves under one id.
_Avoid_: Stream (for the configured unit), job

**Origin**:
The server a channel ingests from.
_Avoid_: Upstream, CDN

**Source**:
A channel's configured input: the origin URL of its manifest or playlist, and its protocol (DASH or HLS).
_Avoid_: Upstream, feed

**DASH description**:
A DASH channel's origin MPD with each Period renamed to the gateway period its segments go to (ADR-0007): while ingesting, the origin's current MPD; once VOD, every period the gateway stored, each described by the origin MPD that listed it (ADR-0008).
_Avoid_: Parsed MPD, upstream MPD (for the renamed one)

## Playback

**Playback**:
One player's viewing of a channel. Its media position and play/pause intent belong to that player, independently of the channel's ingest lifecycle.
_Avoid_: Channel mode (for a player's viewing state)

**Presentation**:
What a channel offers to players: its tracks, the protocols it can be served as, and the DASH manifest or HLS playlists rendered from them for gateway playback or local playback.
_Avoid_: Output, manifest (for both protocols)

**Quality preference**:
A viewer's choice of how one channel plays in their browser: automatic, or one height the player keeps to through reconnects, Period changes and later visits to that channel.
_Avoid_: Pinned track, fixed quality, ABR setting

**Track preference**:
A viewer's choice of which subtitle track plays, as a language and role, or none, and of which audio track plays, as a language and role: remembered in their browser for every channel, not one. Choosing a row in the tracks menu sets it; the `c` key turns the remembered subtitle off and on, which is remembered too, and with no subtitle language chosen yet takes the channel's first subtitle track as the choice. A channel that has a track in that language plays it, through reconnects, Period changes and later visits; on one that has none, the subtitles stay off (the audio is the stream's own default) and the choice is kept for the next channel that has it. On a channel that lacks the remembered language, `c` shows its first subtitle track for that visit only and leaves the choice as it was. With no choice yet, no subtitle is shown, whatever the origin marks as default or forced, and the audio is the stream's own default.
_Avoid_: Subtitle setting, caption preference, default track

## Timeline

**Period**:
A continuous stretch of a channel's timeline. A new one starts when the origin restarts its numbering, including a restart that happened while the gateway was down; a restart of the gateway itself does not start one.
_Avoid_: Epoch, discontinuity

**Representation**:
One encoded track of a stream at one quality: a DASH Representation, an HLS variant, or an HLS audio or subtitle rendition.
_Avoid_: Rep (outside code), variant, rendition, track

**AdaptationSet**:
The group of Representations of one Period that share a media type and, in a decrypt channel, the unit that content keys and decryption decide on: it is stored clear only when every Representation's key is present. Code calls its key `ASKey`.
_Avoid_: AS (outside code), track group

**Segment number**:
A segment's position within its representation, taken from the HLS media sequence or the DASH `$Number$`.
_Avoid_: Sequence, index

**Timeline**:
One representation's periods in time order, each with the lowest and highest segment numbers it has ever published there and the origin discontinuities among them, kept after those segments leave the live window or are trimmed.

**Live index**:
The segment index a channel serves from while it is ingesting.

**VOD index**:
The segment index rebuilt from disk during the VOD transition, which a VOD channel serves from.

## Lifecycle

**VOD transition**:
The move of a channel from ingesting to VOD, which ends when the finished asset is published or fails.
_Avoid_: Finalization, rebuild

**VOD**:
A channel whose ingest is complete and which serves a fixed asset. A static source that is still being ingested is not yet VOD. The one addition a VOD takes is a DASH decrypt channel's withheld segments, fetched once their content keys are added.
_Avoid_: Static channel, archive

**Channel mode**:
Where a channel is in its lifecycle: Live (ingesting a live source), Static ingesting (downloading a bounded source), Transitioning (in the VOD transition), VOD, or VOD failed (ingest has stopped and the VOD transition failed, but can be retried).
_Avoid_: State, status

A Stopped channel (below) has no mode, since it has no runtime.

**Stopped channel**:
A channel the operator took offline: it has no runtime, so ingest, retention, refetch and conversion end and every public endpoint answers as for a channel that is not there, while its configuration and files stay and it is still listed. The operator's intent is stored as the channel's `Enabled` setting, so it stays stopped across a gateway restart, and an edit does not start it; the restart action does. A channel that is not running although its `Enabled` is true failed to start, and is not stopped.
_Avoid_: Paused, disabled, offline (as a noun for the state)

**Ingest hold**:
A gateway-wide stop to fetching and writing segments while the data directory's filesystem is below the stop threshold, ended when free space is back to twice that threshold. It is not a channel mode, and a held channel is not a Stopped channel: it is still Live or Static ingesting, its stored content plays, and the hold itself deletes nothing. The VOD transition, a decrypt conversion and Export are not held.
_Avoid_: Pause (a playback session pauses), stopped channel, low-space mode

**Export**:
A single video file packaged from a VOD channel's chosen Representations, without re-encoding.
_Avoid_: Output, download (for the file or the act of packaging it)

## History

**History**:
How much of a channel's past stays stored: `all`, `limited` (what lies within an age and/or a size limit) or `window` (only the live window). A channel sets it, or inherits the gateway's `store` block whole (ADR-0017). It is not the Channel mode, and it says nothing of whether the channel becomes VOD.
_Avoid_: Retention (outside code), keep-all setting, DVR depth

**Trim**:
Deleting the oldest stored segments of a Live channel whose History is limited: a prefix by segment number of each Representation, never inside the live window. A Static ingesting channel and a VOD are never trimmed.
_Avoid_: Cleanup (`store.cleanup` deletes what leaves a window channel's live window), expire

## Encryption

**Key mode**:
How a channel handles encrypted content, fixed when it is created: Passthrough keeps ciphertext on disk (for AES-128 HLS, serving keys through the key proxy); Decrypt removes the encryption during ingest. For DASH, Decrypt needs content keys.

**Content key**:
A KID:key pair an operator supplies for a DASH channel in Decrypt mode, so ingest can decrypt the AdaptationSets that use that KID.
_Avoid_: License key, CEK

**Withheld segment**:
A segment of a DASH decrypt channel's clear AdaptationSet that was dropped unstored for want of a content key, because its samples rotate to a KID without one or its Representation's init was refused for one. Each is recorded by segment in the AdaptationSet's `decrypt.json`, and a VOD fetches exactly those whose keys are added, nothing else.
_Avoid_: Missing segment (for one the origin failed to serve)

**Decrypt warning**:
A reason a DASH AdaptationSet in a Decrypt channel is not decrypted, or the channel is not served as HLS, reported in the channel status.

**Key proxy**:
The gateway endpoint that serves content keys to players in place of the origin.
_Avoid_: Key server, key relay
