# Passthrough AES-128 keys are persisted on the gateway

In passthrough key mode, the gateway captures each content key during ingest, while the origin's key server is still reachable, and stores it in the channel's `keys.json` (mode 0600). This lets a channel keep playing, including after a gateway restart, when the origin's key server is gone. We accepted that keys now sit on the gateway's disk beside the ciphertext, so content at rest on the gateway is no longer protected; the goal of passthrough is that content stays encrypted over the wire and in CDN caches, and that still holds. Decrypt-mode channels persist the keys they fetch in the same file, so a restart can resume ingest after the key server is gone; they still never serve keys to players.

## Consequences

- Keys must be captured during ingest, not on a player's first request, which may come after the origin is gone.
- The data volume holds key material and must be treated as sensitive, not as a disposable cache.
- DASH differs (noted 2026-12-06): a passthrough DASH channel never holds a key, because PlayReady and Widevine licenses are encrypted for the player's CDM and the gateway only forwards them. A DASH decrypt channel's `content_keys`, supplied by an operator, are stored in `channels.json` (created 0600); the admin API returns only their KIDs.
