# HLS segments keep their encoding and container; no transmuxing

Sluice never re-encodes or remuxes an HLS segment. An MPEG-TS source stays MPEG-TS and is never remuxed into fMP4, so it can only be served as HLS. In passthrough key mode a segment is stored and served byte for byte as the origin produced it; in decrypt mode the only change is ciphertext replaced by cleartext. The gateway may parse a segment, to validate it, read its timing or decrypt its samples in place, but never changes its codec or its container. We chose this over transmuxing so the gateway never has to decode or rewrite media, which keeps segment handling cheap and the output as close to the origin as the key mode allows.

## Consequences

- MPEG-TS has no tfdt box, so an HLS index cannot be rebuilt from segment files alone. Segment timing, discontinuities, and each segment's key URI and IV are persisted beside the segments (`segments.jsonl`, `hls-source.json`) for restart and the VOD transition to work; the keys themselves are in `keys.json` (ADR-0003).
- Validation of encrypted segments can only check length: a sync-byte check on ciphertext rejects every valid segment.
- Amended 2026-12-06: the rule was first "never parse TS"; it is now "parse when needed, never change the encoding or container". Export already parses TS (ADR-0011), and `SAMPLE-AES` decryption on ingest would (ADR-0002). Transmuxing stays out: AES-128 TS is encrypted as whole segments, so a passthrough channel could not be transmuxed without decrypting it.
