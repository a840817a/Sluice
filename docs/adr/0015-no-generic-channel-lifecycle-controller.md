# No generic channel lifecycle controller

A channel starts, stops, restarts, goes VOD, is restored, retries a failed VOD, converts AdaptationSets, fetches withheld segments and runs Exports. A generic controller for all of it was raised in the reviews of 2026-10 and 2026-12, in two forms: a per-channel supervisor with one state table, and a per-channel actor with an event loop. A study of the code on 2026-12-06 rejected both. Each rule such a controller would own already has one owner and a table test: the mode machine (`mode.go`), operation admission and Export conflicts (`operation.go`), restart fields, the actions each mode allows, the kinds of VOD publication (`channelVOD`), and ingest's rest steps. Merging them would give one state space over independent dimensions, larger and harder to read than the parts.

The concurrency rules also differ by phase in ways a generic controller would have to special-case. A publication, once started, completes on a context Stop cannot cancel. Stop holds neither the manager lock nor the channel's config lock while it waits. Some inner waits deliberately stay out of the runtime's WaitGroup. An actor that blocks in Stop while waiting for its own goroutines could deadlock with them. Channels lock independently, a manual VOD transition does not queue behind a slow Stop, Exports run outside the operation lock, and StopAll orders Exports across channels, which a per-channel actor cannot own.

Every lifecycle bug fixed since 2026-09 was a step-order bug inside one operation, and each was fixed by giving that operation one narrow owner (the mode machine, `vodTransition`, one `publishVOD`, the refetch loop moved into the decrypt registry's `Run`). By a rough estimate the rewrite would touch well over a thousand production lines and most of the channel package's lifecycle tests, and it would fix no known bug.

## Consequences

- New lifecycle behaviour gets a narrow owner beside the existing ones, as `channelVOD` and `Manager.Boot` did.
- Known small gaps stay local fixes: the two goroutines that each promote a channel to static ingesting, status reading the mode several times, and the `suppressVOD` map that could be an argument to `start`.
- Reopen this if a third `rt.wg.Add` guard appears outside the runtime, if a new mode or long-running activity needs more than one existing owner to agree, or if a reproduced bug turns out to be two owners disagreeing about a channel's state.
