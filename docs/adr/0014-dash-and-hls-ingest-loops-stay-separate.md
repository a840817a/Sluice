# DASH and HLS keep separate ingest loops

The DASH and HLS watchers each poll their source and turn it into segment tasks. A shared ingest loop for both was proposed and rejected in 2026-09 and 2026-10, and rejected again after a study of the code on 2026-12-06. Only about 40 lines per side are the same rule: finite work waits for queue room while live work may be dropped, a manifest fetch maps HTTP errors the same way, the first poll's failure fails the run while later ones only set the source error, and the poll loop and period registration look alike. Everything else differs for protocol reasons. That includes how totals are counted, the known-segment snapshot, period IDs and restart detection (ADR-0007), the gap rule, poll timing, one goroutine per channel against one per rendition, key registration (HLS only), Rediscover (DASH only) and what is persisted. A shared loop would need per-task callbacks into each side's state and per-target timing rules, so its interface would be as large as the code it moved. It would also split the copy, plan and push order that recent fixes rely on.

We chose to share lower modules instead, and fixes have gone there: the queue's backpressure and in-flight memory (`queue.Broker`), the index's held and let-go marks, `fetch.Origin`, and the `channel.Source` seam for lifecycle. No fix has had to land in both watchers since 2026-09-22.

## Consequences

- A rule that both watchers need goes into a shared lower module or helper (the queue, the index, `fetch`, a key-fetch helper), never into a common loop. This ADR does not stop such helpers.
- The "possible later" features do not need a shared loop: HLS multi-CDN failover (ADR-0002) is HLS discovery plus the protocol-neutral `SegmentTask.FallbackURLs`, and ClearKey (ADR-0010) is key fetching for the decrypt registry.
- Reopen this if a third source protocol is accepted, if one of the shared rules above has to be fixed in both watchers again, or if HLS planning becomes a pure function the way DASH's `planMPD` is.
