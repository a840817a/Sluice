# Sluice

A DASH and HLS live stream gateway that ingests from an origin, caches segments locally, rewrites manifests and playlists with gateway URLs, and serves playback-ready streams to clients. Supports live-to-VOD transitions, multi-CDN fallback, DRM license proxying, AES-128 key brokering, and multi-channel management.

## Features

- **DASH and HLS sources** — A channel ingests either an origin MPD or an HLS playlist, selected per channel with `source_type`
- **Live & VOD** — Serves dynamic (live) or static (VOD) output; auto-transitions when the origin ends
- **Multi-format ingestion** — DASH `SegmentTemplate`, `SegmentList`, and `SegmentBase`; HLS MPEG-TS, fMP4/CMAF, and WebVTT
- **No remuxing** — HLS segments are passed through byte-for-byte; `.ts` in, `.ts` out
- **Cross-protocol output** — Any clear fMP4 channel serves both `manifest.mpd` and `master.m3u8` from the same files on disk (see [Output formats](#output-formats))
- **AES-128 HLS** — Per-channel passthrough (ciphertext on disk, keys brokered by the gateway) or decrypt-on-ingest. Any other `EXT-X-KEY` method, such as `SAMPLE-AES`, is refused: the variant's segments are not stored and it reports a source error naming the method
- **CENC DASH** — Per-channel passthrough, or decrypt-on-ingest with operator-supplied content keys (see [DASH decrypt mode](#dash-decrypt-mode))
- **A/V barrier** — Holds DASH segments until audio and video are temporally aligned before publishing
- **Sliding window** — Configurable `timeShiftBufferDepth` with safe-edge buffer
- **Multi-CDN fallback (DASH)** — Rotates through `<BaseURL>` elements on fetch failure with exponential backoff
- **DRM proxying** — Transparent reverse proxy for PlayReady and Widevine license requests
- **Admin API** — REST API + embedded SPA for channel CRUD and real-time health
- **Prometheus metrics** — Segment throughput, queue depth, write latency
- **Export** — Package a VOD channel's chosen Representations into one regular MP4, without re-encoding (see [Export](#export))
- **State persistence** — Channel state, HLS source description, segment timing, and AES keys survive restarts
- **Graceful shutdown** — HTTP drain completes before ingest workers stop

## Architecture

```
Origin (DASH MPD  |  HLS playlist)
        │
   [Watcher]  ← polls the manifest/playlist; DASH and HLS have
        │        separate watchers behind one channel.Source seam
        │ discovers new segments
   [Broker]   ← priority task queue (dedup + deadline)
        │
   [Fetcher Pool] ← parallel HTTP downloads, retry + fallback
        │
   [Processor] ← validate (MP4 boxes / TS sync bytes / WEBVTT),
        │         optionally AES-128 decrypt, write to disk atomically
        │
   [A/V Barrier] ← hold until audio+video PTS overlap (DASH; HLS
        │           publishes tracks independently)
        │
   [Channel Index] ← in-memory sliding window of published segments
        │
   [Manifest Generator]  →  manifest.mpd
   [Playlist Generator]  →  master.m3u8 + media playlists
        │
   HTTP clients (browser players, CDN edges)
```

**Segment lifecycle:** Discovered → Fetching → Committed → Published → Expired

## Output formats

Output follows the source, except that fMP4 can be served as either protocol:

| Source | `manifest.mpd` | `master.m3u8` |
|--------|----------------|---------------|
| DASH, clear fMP4 | ✅ | ✅ |
| DASH, encrypted | ✅ | ❌ (HLS DRM signalling is out of scope) |
| DASH, decrypt mode, every AdaptationSet decrypted | ✅ | ✅ |
| HLS, fMP4/CMAF | ✅ | ✅ |
| HLS, MPEG-TS | ❌ (would require remuxing) | ✅ |

A channel's `health` endpoint advertises both its primary and, where available, its alternate manifest URL.

Its `drm` field (`playready`, `widevine`) names the DRM systems the channel's served manifests signal right now: a system is `true` when its switch is on and an AdaptationSet or Representation that `manifest.mpd` lists right now carries its ContentProtection or the common `mp4protection` one (a period the manifest leaves out, such as one a hole in the segment numbers cut off, does not count). A clear source, a decrypt-mode channel's decrypted content, an HLS source and a channel that serves nothing yet report neither, whatever the switches say; the switches themselves are `enable_playready` and `enable_widevine` in the channel config. The player page configures a license server only for the systems reported, so a clear live channel plays in a browser without that DRM system, and reads `health` again before each recovery reload, which picks up a live channel that has become protected.

## Getting Started

### Run the published image

The gateway is distributed as a container image, so a host needs nothing
installed — no Go toolchain, no source checkout, no build step.

```bash
docker login ghcr.io          # or: podman login ghcr.io
docker run -d --name sluice \
  -p 8080:8080 \
  -v "$PWD/data:/data" \
  -e SLUICE_ADMIN_PASSWORD=pick-something \
  ghcr.io/a840817a/sluice:latest
```

`SLUICE_ADMIN_PASSWORD` is required: the gateway refuses to start with its
built-in password on any address that is not loopback, because the admin API it
guards can create and delete channels. Rolling back is a tag, not a rebuild —
pin a release tag rather than `:latest` when that matters.

The image ships its own `/etc/sluice/config.yaml`, so no config file has to be
prepared. Everything below is optional tuning.

**Using Podman?** That command needs different flags there — see
[Podman](#podman). For a service rather than a one-off container,
`./deploy/install-quadlet.sh` installs and starts it.

Images are published for `linux/amd64` and `linux/arm64` under one tag; the
right one is selected for you.

### Run with compose

```bash
cp .env.example .env      # then set SLUICE_ADMIN_PASSWORD — it starts empty
make up                   # http://localhost:8080
make logs
make down
```

For DRM playback from a phone or another machine, HTTPS is required: EME needs a
secure context, and `http://<LAN-IP>` is not one while `http://localhost` is.

```bash
make up-tls               # detects this host's address, self-signed cert
```

The browser will warn — the certificate is self-signed and that is inherent.
What it will *not* do is fail with a name mismatch, which cannot be clicked
through: the certificate covers `localhost`, both loopback addresses, this
host's LAN address and the container's own.

### Build from source

Needed only to develop the gateway; running it does not require this.

```bash
go build -o sluice ./cmd/gateway
cp config.yaml.example config.yaml
./sluice -config config.yaml
```

Channels are added at runtime through the Admin API — no restart required.

## Deployment notes

### Disk grows without limit by default

`store.cleanup` defaults to `disabled` and `store.history` to `all`: segments are
never deleted. On a bind mount you can see that happening. In a **named volume you cannot** — it grows
inside the engine's storage until the host disk fills and unrelated services
start failing. A live channel running for days makes this a matter of when.

The bind mount at `./data` is the default for exactly this reason. If you switch
to a named volume (`DATA_MOUNT=sluice-data`), watch it:

```bash
docker system df -v | grep sluice-data
```

`history` is what bounds the growth: see [Bounded history](#bounded-history).
`cleanup: on_expire` deletes a segment when it leaves the live window, and only
for a channel whose history is `window`. For `all` it deletes nothing, and
`limited` deletes by its own limits whatever `cleanup` says. Note the volume also
holds AES-128 content keys, so it is not merely a disposable cache.

To see the use from the gateway, read `GET /admin/api/disk` or the
`mpd_channel_disk_bytes` and `mpd_data_dir_free_bytes` metrics (see
[Disk use](#disk-use)). When free space runs low the gateway warns and then holds
ingest rather than let writes fail (see [Low free space](#low-free-space)).

### Low free space

The gateway reads the free space of the filesystem under `data_dir` at start and
every 30 seconds, and acts on two levels, `store.low_space.warn` (default `10GiB`)
and `store.low_space.stop` (default `2GiB`). A size is an integer followed by `B`,
`KiB`, `MiB`, `GiB` or `TiB`, or `0`, which turns that level off. A size that does
not parse, or a `warn` that is not larger than `stop` while both are on, fails at
start with an error naming the key.

- **Below `warn`:** the gateway only says so: a log line, `low_space.state` `"warn"`
  in `GET /admin/api/disk`, and the metric below.
- **Below `stop`:** every channel that ingests (mode `live` or `static_ingesting`)
  stops fetching and writing segments. A fetch already under way finishes. The
  channel keeps its mode and shows an `ingest_hold` in its status. A static source
  loses nothing: its remaining segments are fetched once the hold ends, and a
  channel whose origin ends meanwhile becomes VOD only then. A live source goes on
  moving: a segment that leaves the origin's window while the channel is held is not
  fetched, and is counted in `segments_dropped` (it is not a `segments_failed`),
  so the channel has a gap where the hold was.
- **Resuming:** the hold ends when free space is back to **twice** `stop`, so a disk
  hovering at the level does not start and stop ingest on every reading. A channel
  created, restarted or restored to live during a hold is held from its first task,
  and a gateway that starts below `stop` holds its channels before they write a
  segment.
  A filesystem smaller than twice `stop` (4 GiB with the default) can never leave a
  hold by itself: the gateway logs a warning at start-up, and `stop` should be
  lowered or the filesystem enlarged.
- **What keeps working:** everything stored plays as before and `/healthz` still
  answers 200. No admin action is refused. A manual transition to VOD completes,
  and writes what the channel had already queued. VOD channels, the fetch of
  withheld segments into a VOD (key rotation) and Exports are not held. Small
  files (sidecars, `decrypt.json`, `hls-source.json`, saved manifests) are still
  written.
- **Nothing is deleted** because space is low. Freeing room is up to the operator.
  A `limited` history (see [Bounded history](#bounded-history)) is a separate thing:
  its limits do not read free space and a hold does not stop them.
- If the platform cannot report free space the hold never engages. A failed reading
  leaves the state as it was, and is logged once per run of failed readings: as a
  warning that low-space protection is off until the space can be read, or, during
  a hold, that ingest stays held. With `warn` and `stop` both 0 nothing is logged.

### Bounded history

`history` says how much of a channel's past stays on disk and is served. A channel
sets it with `history`, `history_max_age` and `history_max_bytes`; the same three keys
under `store` are the default of every channel that sets no `history` of its own.
Such a channel inherits the whole block, limits included, and a channel that sets
`history` uses only the limits it sets itself. A `PUT` that leaves `history` out sets it
back to inheriting.

- **`all`** (the default): keeps every segment, whatever `store.cleanup` says. A channel
  whose origin ends becomes a VOD of everything stored.
- **`limited`**: keeps everything within the limits and deletes the oldest segments
  beyond them, as below. `store.cleanup` does not matter to it.
- **`window`**: serves only the live window (`window.depth`). With
  `store.cleanup: on_expire` a segment that leaves the window is deleted; with `disabled`
  it stays on disk, no longer served, and a VOD transition finds it again.

`history_max_age` is a Go duration such as `168h`; there is no day unit, so `7d` is
refused. `history_max_bytes` is a size in the style of `low_space`: an integer followed
by `B`, `KiB`, `MiB`, `GiB` or `TiB`, such as `500GiB`. `limited` needs at least one.
`0` (`0s` for the age) or an empty value means no such limit, and a limit under another
mode is refused so that a mistyped mode cannot hide it. A bad value in `config.yaml`
fails at start with an error naming the key (`store.history_max_age: invalid duration
"7d" ...`); through the Admin API it is a 400 whose field is `history`,
`history_max_age` or `history_max_bytes` and whose code is `invalid_value`, `required`
(`limited` with no limit) or `not_applicable` (a limit with another mode). `store.history`
is read when the gateway starts, so a changed default reaches an inheriting channel at
the gateway's next start.

**What `limited` deletes, and when.** Each Live channel is checked a minute after it
starts and every minute after that. Within each Representation the oldest segments go,
as a run by segment number, so a trim never leaves a hole in the middle. A segment goes
when either limit says so:

- **Age:** the media newer than it in the same Representation (and in the channel's newer
  periods) adds up to `history_max_age` or more. Each Representation is counted by its own
  segment durations, back from its own newest segment, not by one clock shared by the
  tracks.
- **Bytes:** the channel's `disk.data_bytes` (see [Disk use](#disk-use); every file but
  the Exports, less the decrypt conversion's staging directory) is over
  `history_max_bytes`. That figure is the last walk of the directory, moved by every segment
  stored and deleted since (a walk takes off what was deleted while it ran). The byte limit
  waits for a new walk when the channel starts, and after files were removed without being
  counted, as the decrypt conversion's swap does; a channel with no walk yet is not trimmed
  by bytes.

A Representation always keeps its newest `window.depth` plus `window.safe_edge_buffer`
of media (126 s by default), so a limit shorter than that acts as that window, and the
gateway logs a warning at start. A file modified less than `history_max_age` ago (or
less than that live window ago, if longer) is kept, and so is every segment after it in
its Representation: files copied or restored into the directory stay until their
modification time ages. For the byte limit the guard is the live window alone.

**What it never deletes.** The live window. Any channel that is not Live (static
ingesting, transitioning, VOD, VOD failed), and a DASH channel before it has accepted an
MPD. A period the origin still lists keeps its `init.mp4`, its `segments.jsonl` and its
newest segment in each Representation, and so does one it omits whose newest segment
is no older than the oldest listed period's (an MPD from a lagging edge may omit the
current period); any other period the origin no longer lists is removed whole: its
segments, inits, sidecars and then its empty directories. Nothing else in the
channel directory is touched: `origin.mpd` (the channel's and each period's),
`decrypt.json`, `keys.json`, `hls-source.json`, the Exports and the VOD's files stay.

A `limited` channel is served as an `all` one is: the DASH manifest advertises a 24-hour
time-shift depth and the HLS playlists list everything stored. The manifest lists only
segments still stored, and a player that asks for an earlier one gets a 404. A restart does not fetch a
trimmed segment again, and raising a limit brings nothing back. The VOD of a `limited`
channel holds what the trim left.

**Changing it.** A change to `history`, `history_max_age` or `history_max_bytes` restarts
a running channel, except a VOD. The values are compared as parsed, so `60m` and `1h`, or
inheriting and writing the default out, are no change. The admin page's channel form
has no inherit choice: a new channel starts on the option the gateway default amounts to
(its limits filled in), and the edit form of an inheriting channel shows the history it
runs under; saving sends it explicitly, so the channel then keeps its own setting and no
longer follows a later change of the default. Only while the page does not know the
default yet does the select offer 「依 gateway 預設」, which sends no `history`. The form
asks for confirmation before a change that deletes. Restoring a VOD to live starts a new
run of the channel, so a restored `limited` channel starts trimming, and a restored
`window` one under `on_expire` starts deleting what lies beyond its window.

**Looking at it.** Each channel's status (`GET /admin/api/channels` and
`.../{channelID}/status`) has a `history` object for every configured channel, the
history it runs under, inherited or not:

```json
"history": {"mode": "limited", "max_age_seconds": 604800, "max_bytes": 536870912000,
            "trimmed_files": 1200, "trimmed_bytes": 1258291200,
            "last_trimmed_at": "2026-12-09T03:00:00Z"}
```

`max_age_seconds` and `max_bytes` are left out when there is no such limit. For a running
channel whose history is `limited`, the trim fields count since the channel last started
and are left out while zero. `over_limit: true` means the channel is over
`history_max_bytes` by more than lies outside its live window, which is never trimmed (the
figure also counts files that are not segments, such as inits and playlists). `GET
/admin/api/disk` has `history_default`, the gateway's `store` block as written
(`history`, `history_max_age`, `history_max_bytes`). The log says what happened:

- `channel history`, at each start of a channel: the mode, the limits and whether they are
  inherited.
- `trimmed history`, for each pass that deleted: `files`, `bytes`, `periods_removed` and the
  `rule` (`age`, `bytes` or `age+bytes`).
- `history is over history_max_bytes, and what is over lies inside the live window`, once
  each time `over_limit` begins; `history trim failed`; and
  `history_max_age is shorter than the live window span; the span applies instead`.
- `channel's stored history does not parse; it keeps all its history until the setting is
  fixed`: a hand-edited `channels.json` value that does not parse runs as `all`.

`.tmp-*` files, the leftovers of a write that was killed, are removed from each
Representation directory whenever a channel starts and in the rebuild of a VOD
transition; nothing outside Representation directories is swept.

**Upgrade notes.**

- A `channels.json` that still has `keep_all_segments: false` for a channel no longer
  gets the sliding window: the key is ignored, without a warning, and the channel keeps
  everything until it is edited to `history: window` (or the gateway's `store.history` is
  set to `window`). A `true` needs no change.
- New channels signal no DRM system unless asked for: a create request that leaves
  out `enable_playready` / `enable_widevine` now gets them off (it got them on), and the
  admin form's boxes start unticked. So does an edit that leaves them out, which turned
  them on before. Existing channels are unchanged: one stored with the switches on keeps
  them, and a `channels.json` entry written before the switches existed, which names
  neither, keeps both on.
- The first restart of a `window` channel under `store.cleanup: on_expire` deletes the
  segment files it finds beyond the newest 120 per Representation, such as those an earlier
  run under `all` left, when the channel stores its next segment. A Representation the
  restart could not read (its init or segment timing missing) is left alone.

### Configuration

Two ways in, and they compose: the config file, and `SLUICE_*` environment
variables that override it. Variables exist only for secrets and for values that
differ between hosts running the same image — tuning knobs stay in the file.

| Variable | Overrides |
|---|---|
| `SLUICE_CONFIG` | config file path (same as `-config`) |
| `SLUICE_SERVER_ADDR` | `server.addr` |
| `SLUICE_SERVER_BASE_URL` | `server.base_url` |
| `SLUICE_ADMIN_USERNAME` / `SLUICE_ADMIN_PASSWORD` | `admin.*` |
| `SLUICE_STORE_DATA_DIR` | `store.data_dir` |
| `SLUICE_ORIGIN_AUTH_HEADER` / `SLUICE_ORIGIN_AUTH_VALUE` | `origin.*` |
| `SLUICE_TLS_SELF_SIGNED` / `SLUICE_TLS_IP` | `server.tls.*` |
| `SLUICE_TLS_CERT_FILE` / `SLUICE_TLS_KEY_FILE` | `server.tls.*` |

`SLUICE_ADMIN_PASSWORD` and `SLUICE_ORIGIN_AUTH_VALUE` also accept a `_FILE`
suffix naming a path to read the value from, so Docker and Kubernetes secrets —
which arrive as mounted files — need no wrapper.

To trust a private or corporate CA for origin fetches, mount the bundle and
point Go at it. This **replaces** the system roots rather than adding to them, so
concatenate the public roots into the same file:

```yaml
volumes: [./corp-ca.pem:/etc/sluice/ca.pem:ro]
environment: { SSL_CERT_FILE: /etc/sluice/ca.pem }
```

### Podman

```bash
./deploy/install-quadlet.sh          # or: ./deploy/install-quadlet.sh 0.1.1
```

Installs [`deploy/sluice.container`](deploy/sluice.container) as a systemd
service and starts it. It detects rootful versus rootless and applies what each
one needs — the group-write bit, the `keep-id` mapping, the SELinux relabel —
because each of those was got wrong at least once while this was built.

It stops and tells you where to put a password rather than inventing one, since
a generated password is one nobody recorded.

To try the image without systemd:

```bash
podman run -d --name sluice -p 8080:8080 \
  -v "$PWD/data:/data:Z" \
  -e SLUICE_ADMIN_PASSWORD=pick-something \
  --health-cmd '["/sluice","-config","/etc/sluice/config.yaml","-healthcheck"]' \
  ghcr.io/a840817a/sluice:latest
```

Verified on Podman 5.8.2, rootful and rootless, with SELinux enforcing.

- Rootless needs `UserNS=keep-id:uid=65532,gid=65532` for the bind mount. The
  data directory then stays owned by you and is writable inside.
- **Rootful** needs `chmod 0775` on the data directory instead: the container
  runs as uid 65532 group 0, and a root-owned `0755` directory is not writable.
- On SELinux the mount needs `:Z` — it is denied without it.
- **Podman does not read the image's `HEALTHCHECK`.** The Quadlet unit declares
  `HealthCmd=` itself; a plain `podman run` needs `--health-cmd` in JSON-array
  form, because a plain string is passed to `/bin/sh -c` and this image has no
  shell.
- Rootless cannot bind ports below 1024, so `addr: ":443"` needs a proxy, a port
  mapping, or `net.ipv4.ip_unprivileged_port_start`.

### Docker on Linux

The container runs as uid 65532, while a bind-mounted `./data` belongs to you.
Set `SLUICE_UID=$(id -u)` — `make up` does it for you. Docker Desktop on macOS
maps ownership and does not need this.

## Configuration Reference

```yaml
server:
  addr: ":8080"                    # Listening address
  base_url: ""                     # Empty (default) = relative URLs; see note below
  tls:                             # Optional; omit for plain HTTP
    cert_file: ""                  # Certificate and key files, or:
    key_file: ""
    self_signed: false             # Generate a self-signed certificate at start
    ip: ""                         # Extra SAN entries for it, comma-separated (IPs or DNS names)

admin:
  username: "admin"                # Admin login (login page or HTTP Basic Auth)
  password: "changeme"

origin:
  poll_interval: "2s"              # Manifest/playlist refresh interval
  auth_header: "Authorization"     # Optional; sent on every video request (ADR-0009)
  auth_value: "Bearer <token>"

worker:
  fetch_workers: 4                 # Parallel download workers per channel
  max_retries_static: 5            # Max fetch retries (live and static alike)
  max_segment_bytes: 134217728     # Per-segment memory ceiling; 0 = 128 MiB default
  segment_timeout: "30s"           # Whole-download limit per segment, body included

store:
  data_dir: "./data"               # Segment cache root directory
  cleanup: "disabled"              # disabled | on_expire; any other value fails at start
  low_space:
    warn: "10GiB"                  # Free space below this is reported; 0 = off
    stop: "2GiB"                   # Below this, ingest is held until free space is twice it; 0 = off
  history: "all"                   # all | limited | window; what a channel with no history of its own keeps
  history_max_age: ""              # limited only (0 is accepted anywhere): Go duration such as 168h; empty or 0 = no age limit
  history_max_bytes: ""            # limited only (0 is accepted anywhere): size such as 500GiB; empty or 0 = no byte limit

window:
  depth: "120s"                    # Sliding window size (timeShiftBufferDepth)
  safe_edge_buffer: "6s"           # Buffer behind live edge to prevent player race
```

`base_url` is empty by default, which makes the gateway emit **relative** URLs.
Players resolve those against the URL they fetched the manifest from, so one
configuration is correct at `localhost`, at a LAN address over TLS, and behind a
reverse proxy simultaneously — nothing to change when the address does. Set it
only for a proxy that mounts the gateway under a sub-path (`/sluice/`), where a
root-relative `/v1/...` would escape the prefix.

The source URL is **not** a gateway-level setting — it is per channel (`source_url`), set through the Admin API. Per-channel config is persisted in `{data_dir}/channels.json`.

## API

### Public Endpoints

| Method | Path | Description |
|--------|------|-------------|
| `GET` | `/healthz` | Health check |
| `GET` | `/metrics` | Prometheus metrics |
| `GET` | `/player/{channelID}` | Standalone browser player (no auth) |
| `GET` | `/v1/channels/{channelID}/manifest.mpd` | DASH manifest (rewritten) |
| `GET` | `/v1/channels/{channelID}/master.m3u8` | HLS multivariant playlist |
| `GET` | `/v1/channels/{channelID}/media/{repID}.m3u8` | HLS media playlist for one representation |
| `GET` | `/v1/channels/{channelID}/key/{keyID}` | AES-128 key proxy (passthrough HLS channels) |
| `GET` | `/v1/channels/{channelID}/health` | Channel segment state (JSON) |
| `GET` | `/v1/channels/{channelID}/segments/{periodID}/{repID}/{segFile}` | Media segment (`.m4s`, `.ts`, `.vtt`); the period and representation are encoded as in [ADR-0005](docs/adr/0005-segment-urls-name-their-period.md) |
| `GET` | `/v1/channels/{channelID}/init/{periodID}/{repID}.mp4` | Init segment (fMP4 only) |
| `POST` | `/v1/channels/{channelID}/license/playready` | PlayReady license proxy |
| `POST` | `/v1/channels/{channelID}/license/widevine` | Widevine license proxy |

Endpoints that do not apply to a channel return 404 — see [Output formats](#output-formats). CORS is enabled on all public endpoints.

`keyID` is the gateway's own identifier for a key server URI (a SHA-256 of it), resolved through a registry of URIs seen in that channel's own playlists. The key server URL is never accepted as a request parameter, which would turn the gateway into an open proxy.

### Admin Endpoints (login required)

A browser logs in at `/admin/login`; the session lasts 7 days and ends when the
gateway restarts. Scripts can skip the login page and send HTTP Basic
credentials instead (`curl -u`), as in the examples below.

| Method | Path | Description |
|--------|------|-------------|
| `GET` | `/admin/login` | Login page (no login required) |
| `POST` | `/admin/logout` | End this browser's session |
| `GET` | `/admin/` | Admin SPA |
| `GET` | `/admin/api/channels` | List all channels |
| `POST` | `/admin/api/channels` | Create channel |
| `PUT` | `/admin/api/channels/{channelID}` | Update channel config. A stopped channel stores the new config and stays stopped |
| `DELETE` | `/admin/api/channels/{channelID}` | Stop and remove channel. Its data stays in `{data_dir}/{channelID}/` (a channel later created with the same explicit `id` resumes from it); `?purge=true` removes that data too, except Exports |
| `GET` | `/admin/api/channels/{channelID}/status` | Real-time ingest progress, per-track breakdown, representation status and disk use |
| `POST` | `/admin/api/channels/{channelID}/restart` | Stop and start a channel with its stored config (forces a re-scan and reconnect). On a stopped channel it starts it and stores `enabled: true`, so the channel comes back at the next gateway start; if the start fails the channel stays enabled but not running |
| `POST` | `/admin/api/channels/{channelID}/stop` | Take a running channel offline: ingest, retention and refetch end and every public endpoint answers 404, while its settings and files stay. Stores `enabled: false`, so it stays down across a gateway restart (ADR-0018). 409 `channel_not_running` if it is not running, `wrong_mode` while it is transitioning to VOD, `export_active` while an Export is queued or running |
| `POST` | `/admin/api/channels/{channelID}/transition-to-vod` | Trigger live→VOD transition |
| `POST` | `/admin/api/channels/{channelID}/restore-to-live` | Bring a VOD channel back to live ingest |
| `POST` | `/admin/api/channels/{channelID}/keys` | Add content keys for new KIDs to a DASH decrypt channel |
| `POST` | `/admin/api/channels/{channelID}/exports/preflight` | Say whether a selection can be exported, its options, holes and estimated size |
| `POST` | `/admin/api/channels/{channelID}/exports` | Queue an Export (202; 409 with reasons; 507 when only disk space is short) |
| `GET` | `/admin/api/disk` | Free and total space of the filesystem under `data_dir`, the low-space state, the gateway's history default, the bytes the gateway's directories hold, and the directories that belong to no channel |
| `GET` | `/admin/api/exports` | List Exports, newest first; `?channel=` limits them to one channel |
| `GET` | `/admin/api/exports/{exportID}` | One Export |
| `POST` | `/admin/api/exports/{exportID}/cancel` | Cancel a queued or running Export |
| `DELETE` | `/admin/api/exports/{exportID}` | Delete an ended Export and its file (409 while it is active) |
| `GET` | `/admin/api/exports/{exportID}/file` | Download a completed Export; supports `Range` |

#### Stopped channels

`stop` ends a channel's runtime and keeps everything else: its configuration
stays in `channels.json` with `enabled: false`, its files stay on disk, it is
still listed, and its disk use is still reported. Nothing runs for it, so there
is no cleanup, trim, refetch or conversion, and the public endpoints answer as
for a channel that does not exist (the player page says the channel was not
found or has stopped). Its status has `running: false` and `stopped: true`;
`actions` offers `restart`, which starts it. A channel that is not running but
has `stopped: false` failed to start, or was never started this run. Editing a
stopped channel stores the new settings and does not start it. An Export of it
is refused, content keys are stored without starting it, and `restore-to-live`
or a restart start it.

#### Ingest Progress

Both `GET /admin/api/channels` and `.../{channelID}/status` carry a `progress` object
per running channel. Four of its fields have semantics that are easy to misread:

| Field | Meaning |
|-------|---------|
| `segments_stored` | Cumulative segments written **since the gateway last started this channel**. Not since creation: counters are not persisted, and a restart re-seeds this from what the disk rebuild restored. |
| `total_segments` / `total_known` | Only set for a bounded source (static MPD, HLS VOD). A live channel reports `total_known: false` and no total — it does not have one, so no percentage should be derived. `total_capped: true` means the value is a *floor* (origin enumeration hit an internal cap), and `eta_seconds` is withheld. |
| `segments_failed` | Failed **attempts**. Most are retried and succeed, so a segment that needed three tries adds three here and still arrives. |
| `segments_dropped` | Work genuinely abandoned — expired, evicted under queue pressure, or out of retries. This, not `segments_failed`, is what explains a gap between `segments_stored` and `total_segments`. |

`source_error` is a live condition and clears on the next successful poll. An
HLS channel keeps one per variant: it shows the most recent, and clears only
when no variant is failing.
`last_segment_error` is sticky, so a polling UI cannot miss it.

`tracks` gives the per-representation breakdown (codec, bitrate, resolution,
language, and segment counts). It is driven by the index rather than the manifest,
so a representation dropped by the origin still appears while its segments are on disk.

#### Disk use

Both `GET /admin/api/channels` and `.../{channelID}/status` carry a `disk` object
for every configured channel, running or not: `data_bytes` is the length of every
file in the channel's directory except its Exports, and `export_bytes` the length of
the files under `exports/`. It is left out until the gateway has walked the
channel's directory once, which it does when it starts. Unlike `bytes_stored`, which counts
what the channel has written since it last started, it counts what is on disk.

The gateway walks every directory under `data_dir` at start and then every hour,
and walks one channel's directory again after a purge, when an Export ends or is
deleted, when a DASH decryption conversion or a VOD transition ends, and after a pass
of a `limited` history that deleted segments. In between,
the figure follows the media segments it writes and removes. Files other than media
segments that change in between (an `init.mp4`, sidecars, playlists) are counted by the
next walk, and a segment written while its directory is being walked may be counted
twice or not at all until then.

`GET /admin/api/disk` answers:

```json
{
  "free_bytes": 52428800000,
  "total_bytes": 250059350016,
  "used_bytes": 1048576,
  "leftovers": [{"name": "old-channel", "data_bytes": 0, "export_bytes": 1048576}],
  "low_space": {
    "state": "held",
    "warn_bytes": 10737418240,
    "stop_bytes": 2147483648,
    "resume_at_bytes": 4294967296,
    "since": "2026-12-08T10:15:00Z"
  },
  "history_default": {"history": "all", "history_max_age": "", "history_max_bytes": ""},
  "cleanup": "disabled"
}
```

`free_bytes` is what an unprivileged process may still write, and `free_bytes` and
`total_bytes` are left out where the platform cannot say (they are read on each
request). `used_bytes` adds up every walked directory. `leftovers` lists the
directories under `data_dir` that are not the directory of a configured channel, such
as the Exports a deleted channel left behind, sorted by name.

`low_space` says where the free space stands against the two levels of
[Low free space](#low-free-space): `state` is `ok`, `warn` or `held`, and `since` (when
the state began) is left out while it is `ok`. A level that is off reports `0`, and
`resume_at_bytes` (twice `stop_bytes`) is then `0` too. `history_default` is the
`store` history block of [Bounded history](#bounded-history) as the config spells it,
and `cleanup` is `store.cleanup` (`disabled` when the config leaves it out).

While a channel's ingest is held, its status (in both `GET /admin/api/channels` and
`.../{channelID}/status`) has an `ingest_hold` object, and has none otherwise. Its
`mode` is unchanged, and a channel in `transitioning`, `vod` or `vod_failed` never has one:

```json
"ingest_hold": {"reason": "low_disk_space", "since": "2026-12-08T10:15:00Z",
                "free_bytes": 1932735283, "resume_at_bytes": 4294967296}
```

`free_bytes` is the last reading of the free space.

The admin page shows both: each card has a 「磁碟用量」 line with 「頻道資料」 and 「Export」
(「計算中」 until the first walk ends), the page head shows 「磁碟已用」 and 「磁碟剩餘」
(「未知」 when the call fails or the host cannot say), and 「已刪除頻道留下的資料」 lists the
leftovers. It offers no way to delete them.

Below `store.low_space.warn` the page also shows a notice under its head: 「磁碟空間偏低」
with the free space and the level, and during a hold 「磁碟空間不足」, in the error tone,
saying ingest is held for every channel, that stored content still plays, that nothing
is deleted, and at what free space ingest resumes. Each held channel's card carries
「擷取暫停：磁碟空間不足」 with the time the hold began, keeps its mode badge, and is not
counted under 「異常」 or listed under 「需要處理」. The notice is hidden when the disk
call fails.

#### Create Channel

```bash
curl -u admin:changeme -X POST http://localhost:8080/admin/api/channels \
  -H "Content-Type: application/json" \
  -d '{
    "id": "my-channel",
    "source_url": "https://origin.example.com/live/stream.mpd",
    "enabled": true
  }'
```

`source_url` holds the source URL for both protocols — for an HLS channel it is the playlist URL.

Optional fields:

| Field | Description |
|-------|-------------|
| `title` | Display name in the admin UI |
| `source_type` | `dash` (default) or `hls` |
| `key_mode` | `passthrough` (default) or `decrypt`. Set at creation only; an edit that names a different mode is rejected with 400. For DASH, see [DASH decrypt mode](#dash-decrypt-mode) |
| `content_keys` | `["<32 hex KID>:<32 hex key>", …]`; DASH with `key_mode` `decrypt` only, at least one, one per KID. Admin responses show `content_key_ids` instead of the keys. An edit never changes them; add more with `POST /admin/api/channels/{id}/keys` and `{"content_keys":[…]}` (409 if a KID is already stored, nothing is added) |
| `playready_license_url`, `widevine_license_url` | License servers |
| `enable_playready`, `enable_widevine` | Whether the served manifest keeps that system's ContentProtection and the gateway proxies its licence requests. Both default to false, in a create and in an edit that leaves them out; the admin form's boxes start unticked, and it hints under a licence URL whose box is unticked (the URL is saved all the same) |
| `fetch_headers` | `[{"name":…,"value":…}]` injected into every video request: manifest, playlist, segment, init and AES key |
| `license_headers` | Same shape, injected into DRM license proxy requests |
| `forward_client_ip` | Pass `X-Forwarded-For` to the license server |
| `history` | `all`, `limited` or `window`; left out or empty inherits the gateway's `store` history block (see [Bounded history](#bounded-history)) |
| `history_max_age`, `history_max_bytes` | The limits of `limited`, as `168h` and `500GiB`; `limited` needs at least one that is not `0`, and a limit other than `0` with another mode is refused. `0` or empty = no limit |

#### DASH decrypt mode

The gateway decides per Period and AdaptationSet: when every Representation's `tenc` KID, and every KID in its init's `seig` sample groups, has a content key and the scheme is `cenc` or `cbcs`, it stores the init as a clear one and decrypts each segment in place (no remux), and the served manifest drops that AdaptationSet's `ContentProtection`. Any other AdaptationSet stays encrypted. `cens` and `cbc1` are not supported. A wrong key cannot be detected: its segments decrypt to garbage, not to an error.

Key rotation through `seig` sample groups is supported: each sample is decrypted with the key of the KID its group names, so every KID a track rotates to needs a key. A segment whose own sample group rotates to a KID with no key cannot be stored, because its AdaptationSet is already clear: it is withheld (not served) and the KID is listed in a `missing_key` warning. Each withheld segment is recorded in the AdaptationSet's `decrypt.json` under `withheld`, per Representation: its segment number, its MPD time and duration, its byte range where only a SegmentBase index gives one, and the KIDs it lacks (never a key), so the warning survives a restart. When that key is added the KID leaves the warning at once, and the channel fetches the withheld segments again: while it ingests, a live channel on its next poll and a static one by enumerating its MPD once more; once it is VOD, by fetching once each recorded segment whose KIDs all have keys, its request rebuilt from the record and the origin MPD that described its period (`origin.mpd`, or the period's saved copy), however long ago that MPD's live window closed. The VOD then serves them, its saved `manifest.mpd` and local playlists are rewritten, and only then do they leave `decrypt.json`. Nothing else is fetched: a segment the origin failed to serve while the channel ingested, or one it listed later, is never asked for, so the VOD grows by its withheld segments only. A recorded segment the origin fails to serve stays recorded (with no warning, since the key is held) and is tried once more at the next start of the VOD, or when a key that one of the channel's withheld segments needs is added. A segment a live poll stores after all leaves the record. On a channel with `history: window` and `on_expire` cleanup, so does a segment once its media time (its `tfdt`, recorded with it) falls behind the window the channel keeps of its period, and every segment of a period the channel has let go of; the record holds at most as many segments per Representation as its index does, and a VOD of such a channel fetches only withheld segments that adjoin, by media time, what it publishes of their period; those of a period it publishes nothing of stay recorded but are not fetched. On a `limited` channel a segment leaves the record once the trim has let go of the media time it covers, and a VOD fetches every withheld segment still recorded. The record is written about once a second, less often as it grows (up to every 30 seconds for a record of 15 MB), and when the channel stops: a crash loses what changed since the last write, so a segment withheld then is not fetched into the VOD. Adding a key to a stopped channel does not start it; its next start fetches them: a static MPD is enumerated again, a live channel fetches what its MPD still lists, and once it is VOD it fetches the rest as above.

An AdaptationSet stored encrypted whose stored segments rotate to a KID with no key is not converted when the key in its init arrives: it stays encrypted and its `missing_key` warning names the rotation KID. It is tried again when that KID's key is added, or at the next start.

The channel status lists `decrypt_warnings`, each with a `kind`: `missing_key` (no key for a KID), `unsupported_scheme`, `malformed` (an init or segment could not be read), `key_unmatched` (a key no init or segment seen so far uses; a key used only by later segments' `seig` groups is listed until one of them decrypts), `conversion_failed`, and `hls_closed` (an AdaptationSet is still encrypted, so the channel is not served as HLS). Keys added with `POST /admin/api/channels/{id}/keys` that complete an AdaptationSet already stored encrypted convert it to clear in the background, live or VOD. An AdaptationSet is converted only once every Representation the MPD lists for it has its init stored: one whose init could not be fetched keeps it encrypted until that init is stored and its key held. A converted AdaptationSet's segment and init URLs carry `?c=1` so no cache serves the old ciphertext, and a player that loaded it encrypted must reload. A conversion whose directory swap is stuck halfway blocks the channel's next start until you resolve it by hand; the error names both directories.

Limits to know about:

- A DASH VOD restarts from the `origin.mpd` its transition saved, never from `manifest.mpd`. One whose `origin.mpd` is missing or unreadable comes back VOD failed, with the reason in `vod_warnings`, and serves no manifest; retrying the VOD transition reads `origin.mpd` again. `manifest.mpd` is still written at the transition, for you to take as it is.
- A Representation that joins an AdaptationSet already stored clear, with a KID that has no key (or a scheme that cannot be decrypted), is not stored: its init is refused, none of its segments are stored, and it gets a `missing_key` (or `unsupported_scheme`) warning. It is hidden until then: the DASH manifest and the HLS master playlist leave it out, also after a restart. When its key is added, a live channel that is still polling its origin fetches its init and the segments the origin lists again right away; the Representation then appears and the warning clears. A live or static-ingest channel that fetches nothing more (a stalled stream, or a static MPD already enumerated) tries again only when it is restarted while still ingesting; the segments dropped while its init was refused for want of the key are recorded as withheld, so a channel that is already VOD fetches its init and those segments once, as for other withheld segments.
- A text (or unknown media type) AdaptationSet's segment withheld at the live edge may, once fetched into the VOD, publish one more segment of it than the A/V barrier had let through while live.
- Playback was checked in Chromium with dash.js 4.7.4 and hls.js 1.5.17: `cbcs` with every key, and `cenc` converted after a key was added, over DASH and HLS, including `?c=1` URLs. Whether Safari/AVFoundation accepts the `free` boxes inside `traf` is untested.

## Export

An Export packages a VOD channel's chosen Representations (one video, any number of audio) into one regular MP4. Samples are copied, never re-encoded, and the muxer is pure Go, so the image still needs no ffmpeg (ADR-0011). Start one with the 「匯出」 button on a running VOD channel's card, or with `POST /admin/api/channels/{id}/exports`:

```bash
curl -u admin:changeme -X POST http://localhost:8080/admin/api/channels/my-channel/exports \
  -H "Content-Type: application/json" \
  -d '{"video_rep": "video/avc1", "audio_reps": ["audio/und/mp4a.40.2"]}'
```

`POST .../exports/preflight` takes the same body and always answers 200: whether it is `eligible`, the `reasons` if not, the selectable `options`, the segments it lacks (`holes`), `estimated_bytes` and the free space. An empty body evaluates the default selection (the highest quality video and the preferred audio). `period_id` limits the file to one Period; without it all Periods are joined. A selection whose only problem is missing segments has `overridable: true`; start it with `"allow_holes": true` to skip them.

What is eligible: a clear fMP4 VOD channel (DASH, or HLS fMP4/CMAF), and a DASH channel in `decrypt` key mode whose chosen AdaptationSets are still CENC (`cenc`) or CBCS (`cbcs`) ciphertext on disk, for example because the keys were added after the asset went VOD (ADR-0010) and the gateway now holds every key they need, including those a key rotation names in the init's sample groups. The Export decrypts in memory while it writes the file: the stored files are never modified, the origin is never contacted, and the file has plain `avc1`/`mp4a` sample entries with no `sinf`, `pssh` or `senc`. Whether a Representation is encrypted is judged from the stored init, so a directory the gateway already converted exports as it is. Refused with a reason: `missing_key` (a KID without a key; a KID that only a media segment's own sample group names is found while the job runs and fails it with the same code), `passthrough_encrypted` (key mode `passthrough`), `unsupported_scheme` (anything but `cenc` and `cbcs`), and `hls_cenc` (encrypted HLS fMP4). A muxed fMP4 Representation (one init with an audio and a video trak, as some HLS fMP4 Representations have) is a video option that also carries audio: choosing it brings its first audio track, choosing a separate audio Representation as well replaces that track, and further embedded audio tracks are ignored; `included` in the preflight lists the tracks the file will hold. An init with more than one encrypted track is refused as `unsupported_scheme`, as the channel's own decryption refuses it. An HLS channel stored as MPEG-TS is eligible too (ADR-0011: the demuxer serves Export only; ingest and playback still never parse TS). What a TS Representation holds is read from its stored segments, because every HLS Representation is "video" to the index, audio-only ones included: the streams that the first segment of its first Period lists, each described by the first of that Period's first eight segments that carries its codec parameters. The codecs are H.264 and H.265 video and AAC, MP3, AC-3 and E-AC-3 audio; the streams each Period's first segment lists decide, and anything else (MPEG-2 or MPEG-4 video, DTS, AAC-LATM, AC-3 carried as DVB private data, and so on) is refused as `unsupported_codec` naming the codec. The preflight reads at most the first eight segments of each Period it judges, because a TS stream carries its codec parameters in every segment rather than in an init: a stream the Export would take that none of them carries parameters for (video without SPS and PPS, audio without samples) is refused as `unsupported_codec`, and codec parameters that differ from the previous Period's as `codec_params_differ`. A change later inside a Period is past what the preflight reads, so the preflight still reports the Export eligible, and the job fails as `codec_params_differ` while it indexes the segments, before it writes any of the file. An unsupported embedded audio stream stops the export only when it would be taken: a separate audio Representation replaces it. A muxed Representation brings its first audio stream, as above; the real PTS and DTS of the bitstream are used (33-bit wraps are unwrapped) and what follows an `EXT-X-DISCONTINUITY` is joined to what came before it as a new Period is, aligned by ordinal across the selected Representations (`discontinuity_mismatch` otherwise). HLS AES-128 ciphertext (a `passthrough` channel) is decrypted in memory with the keys the gateway stored in `keys.json`, never by asking the key server; a key it does not hold is `missing_key`. Only TS can be AES-128 ciphertext on disk: ingest validates fMP4 segments as they come, so encrypted fMP4 never reaches the disk. SAMPLE-AES and SAMPLE-AES-CTR streams are detected from the encrypted stream types in the programme map (0xdb, 0xcf, 0xc1, 0xc2) and refused as `ts_sample_aes`. A TS segment the index never recorded (no sidecar entry, so no key or time) counts as a missing segment. Subtitles are not exported, and content missing before the first or after the last known segment cannot be detected, so the file can be shorter than the original.

Files live in `{data_dir}/{channelID}/exports/` next to their metadata (`{id}.json`), are created `0600`, and hold clear media. They are kept until deleted, and deleting a channel does not remove them: the admin page lists the Exports of removed channels so they can be deleted. One Export runs at a time and the rest queue. While one is active, restart, restore-to-live and a config update that restarts the channel are refused with 409. An Export that is queued or running when the gateway stops is marked `failed` (`gateway_restarted`) and its temp file removed, as is one a crash left behind at the next start.

## Disk Layout

```
{data_dir}/
├── channels.json                              # Persistent channel configs
└── {channelID}/
    ├── origin.mpd                             # Last origin MPD (DASH); a VOD restarts from it
    ├── manifest.mpd                           # VOD manifest written at transition (never read back)
    ├── local.mpd | local.m3u8, local_N.m3u8   # VOD playlists with relative URLs (+ local_key_*.key)
    ├── hls-source.json                        # HLS variants + key registry (HLS only)
    ├── keys.json                              # Cached AES-128 keys (HLS, 0600)
    └── periods/
        └── {periodID}/
            ├── origin.mpd                     # The origin MPD that described this period (DASH)
            └── {mediaType}_{asID}/            # e.g. video_0, audio_1, text_2
                ├── decrypt.json               # Decrypt state and withheld segments (DASH decrypt only)
                └── {repID}/
                    ├── init.mp4               # Init segment (fMP4 only)
                    ├── segments.jsonl         # Per-segment timing/key sidecar
                    └── {segNo}.m4s            # Media segments (.m4s | .ts | .vtt)
```

Exports are written beside the periods, in `{channelID}/exports/{exportID}.mp4` with an `{exportID}.json` next to each (see [Export](#export)).

`{periodID}` and `{repID}` are written as is when they consist only of letters, digits,
`.`, `_` and `-`. Any other ID — including the empty ID of a DASH period with no `id`
attribute — is written `~` followed by the ID in unpadded base64url, so an origin ID can
neither vanish from the path nor lead outside the data directory (ADR-0006).

The sidecar exists because MPEG-TS carries no container timing: an HLS index cannot be
rebuilt from the segment files alone, so segment durations, discontinuities, and key
material are recorded alongside them.

## Observability

### Prometheus Metrics

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `mpd_segments_fetched_total` | Counter | `channel`, `status` | Fetch attempts by result (`ok`, `error`, `write_error`) |
| `mpd_segments_published_total` | Counter | `channel`, `media_type` | Segments that passed the A/V barrier |
| `mpd_broker_queue_depth` | Gauge | `channel` | Current task queue depth |
| `mpd_segment_write_duration_seconds` | Histogram | — | Atomic write latency |
| `mpd_channel_disk_bytes` | Gauge | `channel`, `kind` | Bytes a configured channel's directory holds; `kind` is `data` or `exports`. Removed when the channel is deleted |
| `mpd_data_dir_free_bytes` | Gauge | — | Bytes an unprivileged process can still write on the filesystem under `data_dir`; kept as it was where unknown |
| `mpd_data_dir_total_bytes` | Gauge | — | Size of that filesystem; kept as it was where unknown |
| `mpd_data_dir_low_space_state` | Gauge | — | `0` ok, `1` below `store.low_space.warn`, `2` below `store.low_space.stop` and not yet back to twice it (ingest held) |
| `mpd_data_dir_low_space_threshold_bytes` | Gauge | `level` | The two levels, `level` being `warn` or `stop`; `0` for a level that is off |

Metrics are available at `GET /metrics` (no auth required; restrict via firewall in production).

### Structured Logging

All logs are JSON via `log/slog` to stdout. Key log events:

- `watcher stopped, restarting` — origin unreachable, will retry with backoff
- `fetch error` — segment download failed, requeuing
- `segment validation failed` — invalid MP4 box structure, segment dropped
- `segment write failed, requeueing` — disk error, segment will retry

## Live → VOD Transition

When the origin ends, the gateway transitions the channel to VOD. This is not optional and is the same for both protocols: a DASH origin signals the end by changing from `type=dynamic` to `type=static`, an HLS one by every polled playlist reaching `#EXT-X-ENDLIST`. The gateway then:

1. Ingests whatever the final manifest still names
2. Rebuilds the channel index as an unbounded full history, from the segments on disk
3. Switches manifest output to a static (VOD) MPD / a terminated playlist
4. Sets `is_vod: true` in `channels.json`

On restart, channels with `is_vod: true` are restored as VOD directly — no re-ingestion needed.

A VOD serves one run of consecutive segment numbers (the oldest run) of each rendition, so a hole in its stored audio or video ends playback there while what is stored after the hole stays on disk, in `local.*` and in an Export. The channel status says so in `vod_warnings`: one line for the DASH manifest and one per HLS playlist (renditions that end at the same place share a line), each naming how far into the VOD it ends and the period. A hole in text does not shorten the served audio or video (the text track is served cut to its own run), and a hole in a Representation or rendition that carries no timing says nothing of where playback ends; neither is reported. The lines are recomputed whenever the VOD is published again (after withheld segments are fetched or an AdaptationSet is converted) and when it is restored, so filling the hole clears them.

How much history the VOD covers is decided long before the transition, by the channel's `history` (default `all`) and, for `window`, `store.cleanup`: the rebuild can only find what is still on disk, so a `limited` channel's VOD starts where its trim left it.

To undo a transition that fired on an origin hiccup, `POST .../restore-to-live` (「還原直播」 in the admin UI). Nothing is deleted by the restore itself, and the channel goes back to live ingest under its history (a `limited` one trims, and a `window` one under `on_expire` deletes what lies beyond its window, see [Bounded history](#bounded-history)), and the automatic transition is suppressed until the origin delivers a new segment — otherwise the still-finished origin would send it straight back to VOD.

To manually trigger (e.g., when the origin doesn't signal end-of-stream):

```bash
curl -u admin:changeme -X POST \
  http://localhost:8080/admin/api/channels/my-channel/transition-to-vod
```

## Security

- Admin endpoints require a login: a session cookie from `/admin/login`
  (HttpOnly, SameSite=Strict, Secure when the gateway serves TLS itself) or
  HTTP Basic credentials. Admin requests that change state are refused when
  their `Origin` is another site. A failed login is logged with the client
  address and answered after a one-second delay
- The gateway **refuses to start** with the built-in `admin` password on any
  address that is not loopback. Distributing an image means nobody is forced to
  look at `admin.password` before running it, so the check is made at startup
  instead. Loopback is exempt, so local development is unaffected
- `source_url` is validated to allow only `http://` and `https://` schemes
- DRM license requests are forwarded with configurable auth headers; client IP forwarding is opt-in
- The AES-128 key proxy resolves only key URIs seen in the channel's own playlists, never a URL supplied by the caller
- In passthrough mode the content key is cached on the gateway disk (`keys.json`, mode 0600) so playback survives the key server going away. Content stays encrypted over the wire and to the CDN, but is no longer protected at rest on the gateway — use `decrypt` mode only where storing cleartext is acceptable

## Development

```bash
# What CI runs: the Node front-end tests, build, vet, gofmt, the race-enabled Go tests,
# and the deploy settings test
make verify

# Images (ENGINE=podman for Podman)
make image
make image-multiarch

# Run all tests
go test ./...

# Run tests for a specific package
go test ./internal/httpapi/...
go test ./internal/index/...
go test ./internal/queue/...
```

## Dependencies

| Package | Purpose |
|---------|---------|
| `github.com/go-chi/chi/v5` | HTTP router |
| `github.com/unki2aut/go-mpd`, `github.com/unki2aut/go-xsd-types` | MPD XML parsing and marshaling |
| `github.com/abema/go-mp4` | MP4 box parsing (PTS extraction, validation) |
| `github.com/asticode/go-astits`, `github.com/bluenviron/mediacommon/v2` | MPEG-TS demuxing and codec parsing, for Export only (`internal/tsdemux`, ADR-0011) |
| `github.com/prometheus/client_golang` | Prometheus metrics |
| `github.com/google/uuid` | Channel and period identifiers |
| `go.yaml.in/yaml/v4` | Configuration file parsing |

HLS playlist parsing and generation are implemented in-tree (`internal/hlssrc`, `internal/hlsout`) with no third-party dependency.
