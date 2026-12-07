# Stored origin IDs are encoded

A segment is stored at `{data}/{channel}/periods/{period}/{mediaType}_{as}/{representation}/`, and the period and representation IDs of a DASH source are whatever the origin's MPD says. Joined into the path raw, the empty ID of a period with no `id` attribute drops out of the path, so its files land one level too high and cannot be rebuilt from disk, and an ID containing `/` or `..` places files outside the data directory, which lets whoever controls an origin's MPD write anywhere the gateway can. The period ID, the AdaptationSet ID in `{mediaType}_{as}` and the representation ID are therefore each written as one directory name, in the encoding ADR-0005 gives a period ID in a URL (`pathseg.Encode`). URLs and directories share `internal/pathseg`, so they can never encode the same period ID differently. A representation ID is the exception: its URL segment uses ADR-0005's looser rule, so `audio=128000` is raw in a URL and encoded on disk. We chose encoding over rejecting unsafe IDs, because the empty ID is legal DASH and would have needed a substitute ID anyway.

## Consequences

- An ID made only of the plain characters is its own directory name, which covers every HLS source and most DASH sources.
- A directory whose name is not the canonical encoding of an ID is not read (ADR-0012).
- An ID longer than about 190 bytes encodes to more than the 255-byte file name limit, and its segments fail to store with only a write error. Possible later (recorded 2026-12-06): give such an ID a hashed directory name, with a mapping file to recover the ID.
