# Compatibility with versions that were never deployed is removed

As of 2026-11-17 the gateway has never been deployed: no data directory, channel store or player outside development was written by an earlier version. Code that keeps old data and old names readable therefore protects nothing, and each such path is one more case every change has to keep working. We remove that compatibility instead of carrying it, and accept that a development data directory written by an older build may have to be cleared. Each section below withdraws one compatibility decision an earlier ADR or change made. Protection against formats changing in future, such as a state file's version check that discards a mismatching file, is not compatibility with the past and stays.

## Unencoded directories (ADR-0006)

A directory whose name is not the canonical encoding of the ID it decodes to, including one that does not decode at all, is not read: the scan of a channel skips it and logs one warning naming its path, and a decrypt conversion skips it too. A representation's directory is always the one its ID encodes to, and an init is reused only from there. This withdraws ADR-0006's first form, which read a directory written before the encoding existed in place.

## Saved-manifest-only VOD (ADR-0010)

A restarted DASH VOD reads only the `origin.mpd` its transition saved in the channel directory, with each period's saved `origin.mpd` put back (ADR-0008). When that file cannot be read, the channel starts VOD failed, with the reason in its VOD warnings, and an operator can retry the transition, which reads the file again. `manifest.mpd` is still written at the transition for operators to take as it is; the gateway no longer reads it. Within the run that wrote them, a failure to write either file is still only a warning (ADR-0004). This withdraws the fallback that served the saved `manifest.mpd` byte for byte when the origin MPD was missing; nothing could describe such a VOD's stored media again, so ADR-0010 had left it unconverted when keys were added.

## External names

Names that operators, configs and clients see were renamed without keeping the old ones readable. A channel's `mpd_url` became `source_url` in its config, in its status and as the prefix of its validation errors (`source_url: `), because an HLS channel puts a playlist URL there. "Upstream" became "origin", the word the rest of the project uses: the `origin:` section of `config.yaml`, the `SLUICE_ORIGIN_AUTH_HEADER` and `SLUICE_ORIGIN_AUTH_VALUE` variables, the saved `origin.mpd`, the Go identifiers, and log and error text. A development `data/` directory or `config.yaml` that uses an old name must be edited or cleared; nothing reads the old names.

The channel directory's `origin.mpd` and each `periods/{period}/origin.mpd` share a name and live in different directories; both are the MPD the origin served. `max_retries_static`, `source_type`, the package name `internal/mpd` and `hls-source.json` keep their names, as does the license proxy's use of "upstream" for the license server.
