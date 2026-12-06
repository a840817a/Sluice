# Decrypted DASH AdaptationSets are rewritten in place

Part withdrawn by [ADR-0012](0012-undeployed-compatibility-removed.md): a VOD restored from its saved manifest alone.

For a DASH channel in decrypt mode, Sluice decides per Period and AdaptationSet: when every Representation's `tenc` KID, and every KID its init's `seig` sample groups name, has a content key and the scheme is `cenc` or `cbcs`, it stores the AdaptationSet clear; otherwise it stores it as the origin produced it. Once an AdaptationSet is stored clear, a segment whose samples rotate to a KID with no key, or a Representation joining it with such a KID, cannot be stored clear and is not stored at all: it is withheld (recorded, not served) until the key arrives. The init is rewritten as a clear one (the encrypted sample entry takes its `frma` format; `sinf` and `pssh` are dropped), and each segment is decrypted where its samples lie in `mdat`. The boxes in `moof` that only describe the encryption (`senc` and its PIFF form, `saiz`, `saio`, `pssh`, and the `sgpd` and `sbgp` of `seig` sample groups) keep their size but are retyped to `free`. We chose this over remuxing because a segment then keeps its length and every box its offset, so `trun` data offsets, `sidx` entries and SegmentBase byte ranges stay valid with nothing recomputed.

Keys added later convert an AdaptationSet already stored as ciphertext: a clear copy is written to a staging directory and swapped in with two renames. Its segment and init URLs gain `?c=1` (the AdaptationSet's `url_version` in `decrypt.json`, set when a conversion rewrote its files) so no cache serves the old bytes, and players that loaded it encrypted must reload. ~~A VOD restored from its saved manifest alone, with no stored origin MPD to re-decide from, is not converted when keys are added; it keeps its ciphertext and carries a warning.~~ Withdrawn by ADR-0012: such a VOD now starts VOD failed. A wrong key cannot be detected: AES-CTR and AES-CBC decrypt any bytes without error, so a mistyped key yields unplayable segments, not a failure.

`key_mode` is fixed when the channel is created, and content keys are append-only: a KID the channel already holds is refused (`key_exists`), so a key cannot be replaced. We chose this so a stored AdaptationSet never has to be re-decided against a different key or mode. The cost is that a mistyped key, or a change between passthrough and decrypt, means recreating the channel.

## Possible later

Not built, but technically open; recorded 2026-12-06 so they are not mistaken for decisions against.

- ClearKey (`org.w3.clearkey`): its license server returns the content keys as plain JSON, so the gateway could fetch them itself, as it fetches HLS AES-128 keys, instead of an operator supplying `content_keys`.
- The other two CENC schemes, `cens` (AES-CTR with a pattern) and `cbc1` (full-sample AES-CBC). The in-place rewrite would carry over; they are left out only because DRM systems and players rarely use them.
