# Output protocol follows the source protocol

A channel serves the protocol its source uses: an HLS source is served as HLS playlists, a DASH source as a DASH manifest. A channel serves both only when its segments are fMP4/CMAF and clear, because only then can one set of files on disk back both protocols without transmuxing (ADR-0001). DASH output for such an HLS source is synthesized into the existing manifest generator rather than written by a second one. A DASH channel whose AdaptationSets are all clear, whether originally or after decryption (ADR-0010), serves HLS; one encrypted AdaptationSet keeps HLS closed.

`SAMPLE-AES` and FairPlay are not built yet. Both are possible later (below), not decided against. Until then an HLS source whose `EXT-X-KEY` method is anything but `NONE` or `AES-128`, such as `SAMPLE-AES`, is refused (since 2026-12-06): its segments are not stored and the variant reports a source error naming the method. Before that it was stored as if clear, and players got ciphertext with no `EXT-X-KEY` to say so.

## Out of scope

- Remuxing MPEG-TS sources to DASH (ADR-0001, reconfirmed 2026-12-06).

## Possible later

Not built, but technically open; recorded 2026-12-06 so they are not mistaken for decisions against.

- FairPlay, and HLS DRM signalling for encrypted DASH sources (today a DASH channel with an AdaptationSet still encrypted does not serve HLS). The stored ciphertext fMP4 could be served as HLS with a `SAMPLE-AES` `EXT-X-KEY` per key and a FairPlay license proxy beside the PlayReady and Widevine ones. Limits: only `cbcs` sources qualify, the `skd://` URI is provider-specific and rarely in the MPD (so it would come from channel config), and it cannot be verified without FairPlay credentials and Apple devices. HLS sources encrypted with `SAMPLE-AES` belong to the same piece of work: with an `skd://` key they are FairPlay, which the gateway can only pass through behind the same license proxy; with a plain key URI they could be passed through like AES-128 (ADR-0003), or decrypted in place on ingest (ADR-0001 allows parsing TS but not changing its encoding). Until then such a source is refused (above).
- Multi-CDN failover for HLS sources, as DASH already rotates `<BaseURL>`s: extra source URLs per channel, tried in turn on fetch failure. Needs media sequence numbers that agree across CDNs, and possibly different key URIs per CDN. Not built because multi-CDN HLS origins have been rare for the deployments this serves.
