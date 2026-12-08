# Low disk space holds ingest at the fetch pool and deletes nothing

Ingest never looked at free space. On a full disk a segment write failed, was retried five times and dropped, the channel still reported Live, and the channel store's own writes could fail with it. As of 2026-12-08 the gateway reads the free space of the filesystem under `data_dir` every 30 seconds and acts on two thresholds, `store.low_space.warn` (default 10 GiB) and `store.low_space.stop` (default 2 GiB). Below warn it tells the operator: the admin page, a metric and one log line per crossing. Below stop it holds ingest for every Live and Static ingesting channel until free space is back to twice the stop threshold, so that it does not flap at the edge. Both are on by default; `0` turns one off.

Low space never deletes a segment. Deleting the oldest to make room looks convenient, but it lets one misconfigured channel eat another's history, and it cannot be undone. A hold costs a live channel the segments its origin's window rolls past, and costs a static source nothing; everything already stored stays and keeps playing. Deletion comes only from a limit an operator set.

The ingest hold is not a channel mode. A held channel is still Live or Static ingesting: its manifest and playlists are served, its origin is still polled, an origin that ends is still noticed, and every admin action is still allowed. The hold is a second, independent fact about the gateway, so it has its own narrow owner (`lowspace.go`) beside the mode machine and the operation lock, as ADR-0015 asks, and the status reports it in `ingest_hold` next to `mode`.

The hold is applied in one place: a fetch pool takes no task from its broker while the hold is engaged and the channel's mode is Live or Static ingesting. Two other places were studied and rejected. Stopping the watchers from enqueuing would need the same rule in the DASH and the HLS watcher (ADR-0014), would leave up to a full queue of work still being written, would let a static source's `Run` return with segments unqueued, which the supervisor reads as a finished asset, and would advance the DASH watcher's last-known segment past work it never queued. Cancelling and restarting the source would re-plumb the once-per-runtime source lifecycle that stopping admission relies on, and a DASH static source would enumerate its whole asset again.

Gating the pool gives the behaviour for free. A static source's producer blocks on a full queue, its tasks have no deadline and spend no retry while they wait, so it resumes where it stopped and stores exactly what an unheld ingest stores. A live source's tasks wait with their deadlines; on release the pool fetches what the origin's window still lists and drops the rest, which is the set a restart would fetch. While held, expired tasks are pruned so that they cannot crowd segments still in the window out of the queue.

## Consequences

- The VOD transition, its fetch of withheld segments (ADR-0013), a DASH decrypt conversion and Export are not held: each writes a bounded amount, and holding the transition could leave a channel VOD failed. A manual transition to VOD during a hold drains the queue and so writes below the stop threshold.
- Small files are still written during a hold: sidecar records for work in flight, `decrypt.json`, `hls-source.json`, per-period origin MPDs. Work in flight when the hold engages, at most a few segments per fetch worker, completes.
- Segments a live origin rolls past during a hold are counted in `segments_dropped`. A restart over the same gap counts nothing.
- A hold leaves a hole in a live channel's stored history, as a dropped segment or a missed window does. What is served around a hole is the manifest and playlist generators' business, not the hold's.
- `/healthz` stays 200 during a hold. A failing health check restarts the container, which frees no space and interrupts playback.
- Where free space cannot be read (non-unix builds), the hold never engages. A reading that fails during a hold keeps the hold.
- The check runs every 30 seconds, so a burst that fills the last 2 GiB faster than that still meets the old write failures.
