# A VOD fetches exactly the segments it withheld

A DASH decrypt channel cannot store a segment whose key it does not hold once its AdaptationSet is stored clear (ADR-0010), so it withholds it. Each withheld segment is recorded in its AdaptationSet's `decrypt.json`, per Representation: its number, its MPD time and duration, its byte range where only a SegmentBase index gives one, its decode time, and the KIDs it lacks (never a key). When a missing key is added, a channel that still ingests picks the segments up from its origin as usual; a VOD fetches once each recorded segment whose KIDs are now all held, rebuilding the request from the record and from the origin MPD that described its period (ADR-0008), however long ago that MPD's live window closed. Only then does the VOD republish and the segment leave the record. Nothing else is fetched: a segment the origin failed to serve while the channel ingested, or one it listed later, is never asked for, so a VOD grows by its withheld segments only.

We chose a per-segment record over recording only the missing KIDs and fetching the VOD's frozen window again. That design (reviewed and rejected 2026-11-30) fetched unrelated gaps, could lengthen a finished VOD, and lost every task of a dynamic MPD whose deadline had passed. Adding a key to a VOD or a stopped channel fetches automatically rather than being left to the operator (decided 2026-11-30).

## Consequences

- The record is kept in memory and written about once a second, less often as it grows (up to every 30 seconds for 15 MB), and when the channel stops. A crash loses what changed since the last write: a segment withheld then is never fetched into the VOD.
- On a channel that expires old segments, a recorded segment leaves the record once it falls behind the window the channel keeps of its period. The record is capped at ten times the representation's ring, and the gateway logs a warning each time a segment is dropped past the cap, because a stalled live edge commits nothing and so expires nothing.
- A recorded segment the origin fails to serve stays recorded, without a warning since its key is held, and is tried again at the next start of the VOD or when another key it needs is added.
- A stopped channel is not started by adding a key; its next start fetches.
