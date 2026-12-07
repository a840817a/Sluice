# Compatibility with versions that were never deployed is removed

As of 2026-11-17 the gateway has never been deployed: no data directory, channel store or player outside development was written by an earlier version. Code that keeps old data and old names readable therefore protects nothing, and each such path is one more case every change has to keep working. We remove that compatibility instead of carrying it, and accept that a development data directory written by an older build may have to be cleared. Each section below withdraws one compatibility decision an earlier ADR or change made. Protection against formats changing in future, such as a state file's version check that discards a mismatching file, is not compatibility with the past and stays.

## Unencoded directories (ADR-0006)

ADR-0006 kept a period or representation directory written before the encoding existed readable: the rebuild took a name that does not decode as the raw ID it was written under, and read that directory in place. That is withdrawn. A directory whose name is not the canonical encoding of the ID it decodes to, including one that does not decode at all, is no longer read: the scan of a channel skips it and logs one warning naming its path, and a decrypt conversion skips it too. A representation's directory is always the one its ID encodes to, and an init is reused only from there.

## Saved-manifest-only VOD (ADR-0010)

A DASH VOD restarted without the `upstream.mpd` its transition saved used to fall back to the `manifest.mpd` saved beside it and serve that file byte for byte. Nothing could describe its stored media again, so ADR-0010 left such a VOD unconverted when keys were added, with a `conversion_failed` warning. That fallback is withdrawn. A restart reads only `upstream.mpd`, with each period's saved `origin.mpd` put back (ADR-0008); when `upstream.mpd` cannot be read, the channel starts VOD failed, with the reason in its VOD warnings, and an operator can retry the transition, which reads `upstream.mpd` again. Within the run that wrote them, a failure to write either file is still only a warning (ADR-0004). `manifest.mpd` is still written at the transition for operators to take as it is; the gateway no longer reads it.

## External names

Names that operators, configs and clients see were renamed without keeping the old ones readable. The source URL of a channel was `mpd_url` although an HLS channel puts a playlist URL there, and the server that serves the media was called "upstream" while the rest of the project says origin. A development `data/` directory or `config.yaml` that uses an old name must be edited or cleared; nothing reads the old names.

| Old | New |
|---|---|
| JSON `mpd_url` (channel config and status) | `source_url` |
| Go field `MPDURL` | `SourceURL` |
| validation error prefix `mpd_url: ` | `source_url: ` |
| `config.yaml` section `upstream:` | `origin:` |
| Go type `UpstreamConfig`, field `Upstream` | `OriginConfig`, `Origin` |
| `SLUICE_UPSTREAM_AUTH_HEADER`, `SLUICE_UPSTREAM_AUTH_VALUE` | `SLUICE_ORIGIN_AUTH_HEADER`, `SLUICE_ORIGIN_AUTH_VALUE` |
| `upstream.mpd` in the channel directory, `vodUpstreamFile` | `origin.mpd`, `vodOriginFile` (since 2026-11-25 `store.OriginMPDFileName`) |
| "upstream" in log and error text | "origin" |

The channel directory's `origin.mpd` and each `periods/{period}/origin.mpd` share a name and live in different directories; both are the MPD the origin served. The ADR-0010 section above names the file as it was then, `upstream.mpd`. `max_retries_static`, `source_type`, the package name `internal/mpd` and `hls-source.json` keep their names, as does the license proxy's use of "upstream" for the license server.
