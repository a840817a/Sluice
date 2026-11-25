package dashingest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/fetch"
	"github.com/a840817a/sluice/internal/index"
	imdp "github.com/a840817a/sluice/internal/mpd"
	"github.com/a840817a/sluice/internal/progress"
	"github.com/a840817a/sluice/internal/queue"
	"github.com/a840817a/sluice/internal/store"
	"github.com/a840817a/sluice/internal/validate"
)

// Watcher polls the origin's MPD and enqueues new segment tasks.
type Watcher struct {
	cfg       config.Config
	ci        *index.ChannelIndex
	broker    *queue.Broker
	channelID string

	// origin makes every request this watcher sends to the origin, with the
	// channel's headers (rotated live by the admin API) and the gateway's auth
	// header.
	origin *fetch.Origin

	// prog records ingest progress for the admin UI. Nil is valid and means
	// "record nothing" — every Counters method tolerates a nil receiver.
	prog *progress.Counters

	// desc is the channel's DASH description, which every fetched MPD is
	// accepted into. Its lock is taken after mu, never before.
	desc *Description

	mu sync.Mutex
	// lastKnown tracks the highest seen segment number per representation key.
	lastKnown map[string]uint64
	// firstMPD is called once the first MPD is processed (OnFirstMPD).
	firstMPD func()
	// runCtx is the context of the latest Run. It outlives a Run that
	// returned for a static MPD until the channel stops admitting work, and
	// bounds the extra passes Rediscover runs for one.
	runCtx context.Context
	client *http.Client
}

// SetProgress attaches the channel's progress counters. Must be called before Run.
func (w *Watcher) SetProgress(p *progress.Counters) { w.prog = p }

// OnFirstMPD has fn called once, when Description().Live first returns an
// MPD this watcher read. Must be called before Run.
func (w *Watcher) OnFirstMPD(fn func()) { w.firstMPD = fn }

// NewWatcher creates a Watcher for the given channel.
// lastKnown is seeded from ci so that segments already on disk are not
// re-downloaded, while segments missed during downtime (still in the
// origin's DVR window) are discovered and fetched on the first MPD poll.
//
// headers carries the channel's FetchHeaders. They are needed here and not only
// in the segment fetcher: an origin that requires an auth header for segments
// almost always requires it for the manifest too.
func NewWatcher(cfg config.Config, channelID string, origin *fetch.Origin, ci *index.ChannelIndex, broker *queue.Broker) *Watcher {
	lk, _ := snapshotTrackedSegments(channelID, ci)

	return &Watcher{
		cfg:       cfg,
		ci:        ci,
		broker:    broker,
		channelID: channelID,
		origin:    origin,
		desc:      NewDescription(cfg.Store.DataDir, channelID, ci),
		lastKnown: lk,
		client:    &http.Client{Timeout: 10 * time.Second},
	}
}

// Description returns the channel's DASH description, which this watcher
// keeps current while it runs.
func (w *Watcher) Description() *Description { return w.desc }

// Run starts the watcher loop. It fetches the MPD once immediately, then
// re-polls according to MinimumUpdatePeriod (dynamic) or returns after
// the first fetch (static).
func (w *Watcher) Run(ctx context.Context) error {
	w.mu.Lock()
	w.runCtx = ctx
	w.mu.Unlock()
	p, raw, err := w.fetchMPD(ctx)
	if err != nil {
		w.prog.SetSourceError("manifest", err.Error())
		return fmt.Errorf("initial MPD fetch: %w", err)
	}
	w.prog.ClearSourceError()
	w.processMPD(ctx, p, raw)

	if p.Type == imdp.PresentationStatic {
		return nil // static: one-shot
	}

	// Dynamic: poll at MinimumUpdatePeriod.
	interval := p.MinimumUpdatePeriod
	if interval <= 0 {
		interval = w.cfg.Origin.PollInterval
	}
	if interval <= 0 {
		interval = 5 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			p, raw, err := w.fetchMPD(ctx)
			if err != nil {
				slog.Warn("MPD poll failed",
					"channel", w.channelID,
					"url", w.cfg.Origin.SourceURL,
					"err", err,
				)
				// A failing origin is a live condition, not a historical event:
				// it is cleared as soon as a poll succeeds, so the admin UI shows
				// "degraded now" rather than "was unhappy at some point".
				w.prog.SetSourceError("manifest", err.Error())
				continue
			}
			w.prog.ClearSourceError()
			w.processMPD(ctx, p, raw)
			// The stream ended: the origin now describes a finished asset.
			// Returning nil is how a source reports "ingest complete" — the
			// channel manager turns that into the VOD transition, the same way
			// it does for an HLS source whose variants all reach ENDLIST.
			// processMPD ran first on purpose: the final static MPD names the
			// whole timeline, so any tail segments the last dynamic MPD had
			// already rolled out of its window get enqueued before we stop.
			if p.Type == imdp.PresentationStatic {
				slog.Info("origin stream ended", "channel", w.channelID)
				return nil
			}
			// Adjust interval if the MPD changed it.
			newInterval := p.MinimumUpdatePeriod
			if newInterval <= 0 {
				newInterval = w.cfg.Origin.PollInterval
			}
			if newInterval > 0 && newInterval != interval {
				interval = newInterval
				ticker.Reset(interval)
			}
		}
	}
}

// Rediscover offers again the segments of the representations repKeys
// name (queue.RepKey) that are not stored: they were enqueued once and
// dropped unstored, and something has changed that may let them be stored
// now. The broker ignores a segment that is still queued or in flight.
//
// For a dynamic MPD it makes the next poll enqueue every segment the origin
// lists for them above the highest one the index tracks, as for a
// representation seen for the first time when it tracks none. A dropped
// segment below the highest tracked one needs nothing: every poll offers it
// again, as long as the MPD still lists it (shouldFetchDynamicSegment).
//
// A static MPD is not polled again, so Rediscover enumerates the last one
// once more for those representations, in the background, while the Run
// that read it has not been cancelled, which the VOD transition does first.
// A watcher whose channel has no running ingest offers nothing, and neither
// does an empty repKeys.
func (w *Watcher) Rediscover(repKeys []string) {
	if len(repKeys) == 0 {
		return
	}
	var presentMax map[string]uint64
	if w.ci != nil {
		presentMax, _ = snapshotTrackedSegments(w.channelID, w.ci)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, k := range repKeys {
		if held := presentMax[k]; held > 0 && held < w.lastKnown[k] {
			w.lastKnown[k] = held
		} else if held == 0 {
			delete(w.lastKnown, k)
		}
	}
	p, ctx := w.desc.Live(), w.runCtx
	if p == nil || p.Type != imdp.PresentationStatic || ctx == nil || ctx.Err() != nil {
		return
	}
	want := make(map[string]bool, len(repKeys))
	for _, k := range repKeys {
		want[k] = true
	}
	// Not counted anywhere: it only feeds this channel's broker, and stops
	// as soon as ctx ends.
	go w.rediscoverStatic(ctx, p, want)
}

// rediscoverStatic pushes the segments of static MPD p for the
// representations want names that are not on disk.
func (w *Watcher) rediscoverStatic(ctx context.Context, p *imdp.ParsedMPD, want map[string]bool) {
	tasks, _ := w.discoverTasks(ctx, p, time.Now(), nil, nil, nil)
	for _, t := range tasks {
		if !want[t.RepKey()] {
			continue
		}
		loc := store.RepLocation{DataDir: w.cfg.Store.DataDir, ChannelID: w.channelID,
			PeriodID: t.PeriodID, MediaType: t.MediaType, ASID: t.ASID, RepID: t.RepID}
		if store.SegmentOnDisk(loc.Dir(), t.SegNo) {
			continue
		}
		if !w.broker.PushPreserving(ctx, t) {
			return
		}
	}
}

// UpstreamType reports the presentation type of the most recently fetched MPD
// ("dynamic" or "static"), or "" before the first fetch.
//
// It is the DASH answer to the same question EndListProgress answers for HLS:
// has the origin declared the stream finished yet.
func (w *Watcher) UpstreamType() string {
	p := w.desc.Live()
	if p == nil {
		return ""
	}
	return string(p.Type)
}

// fetchMPD fetches the origin's MPD and returns it parsed and as raw bytes.
func (w *Watcher) fetchMPD(ctx context.Context) (*imdp.ParsedMPD, []byte, error) {
	data, err := w.origin.Get(ctx, w.client, w.cfg.Origin.SourceURL, fetch.MaxManifestBytes)
	if se := (*fetch.StatusError)(nil); errors.As(err, &se) {
		return nil, nil, fmt.Errorf("origin MPD status %d", se.Code)
	}
	if err != nil {
		return nil, nil, err
	}
	p, err := imdp.Parse(data)
	if err != nil {
		return nil, nil, err
	}
	return p, data, nil
}

// processMPD accepts origin, parsed from raw, into the description and
// enqueues the segments the accepted MPD lists.
func (w *Watcher) processMPD(ctx context.Context, origin *imdp.ParsedMPD, raw []byte) {
	now := time.Now()
	presentMax, knownSegs := snapshotTrackedSegments(w.channelID, w.ci)

	w.mu.Lock()
	first := w.firstMPD
	w.firstMPD = nil
	snapshot := make(map[string]uint64, len(w.lastKnown))
	for k, v := range w.lastKnown {
		snapshot[k] = v
	}
	w.mu.Unlock()
	// What the gateway holds or has queued for a representation, from which
	// Accept starts a restart period (ADR-0007). It reads only copies:
	// Accept must not take w.mu.
	held := func(k string) uint64 { return max(presentMax[k], snapshot[k]) }
	p := w.desc.Accept(raw, origin, held, now)
	if first != nil {
		first()
	}

	tasks, truncated := w.discoverTasks(ctx, p, now, snapshot, presentMax, knownSegs)

	// A static MPD names its whole asset in one pass, and static discovery does
	// not filter out what is already on disk, so the task count here is the
	// channel's complete segment count — the only honest denominator for a
	// download bar. A dynamic MPD deliberately gets none: a live stream has no
	// total, and inventing one is the bug this reporting replaces.
	if p.Type == imdp.PresentationStatic {
		w.prog.SetExpectedTotal(uint64(len(tasks)))
		if truncated {
			w.prog.MarkCapped()
		}
	}

	// Fed in presentation order, as discoverTasks returns them, so a bounded
	// queue holds every representation's next segments.
	for _, t := range tasks {
		if p.Type == imdp.PresentationStatic {
			if !w.broker.PushPreserving(ctx, t) {
				return // context cancelled mid-enumeration; Run reports it
			}
		} else {
			w.broker.Push(t)
		}
		// Update lastKnown using the same rep-level key format as DiscoverTasks.
		rk := t.RepKey()
		w.mu.Lock()
		if t.SegNo > w.lastKnown[rk] {
			w.lastKnown[rk] = t.SegNo
		}
		w.mu.Unlock()
	}

	// Ensure index has period state for each period in the MPD.
	for _, period := range p.Periods {
		w.ci.Period(period.ID)
	}
}

// discoverTasks returns the segment tasks p lists, of every addressing
// scheme, in presentation order (lowest Priority first), and whether
// DiscoverTasks truncated them. now and the arguments after it filter a
// dynamic MPD's segments as DiscoverTasks describes.
func (w *Watcher) discoverTasks(ctx context.Context, p *imdp.ParsedMPD, now time.Time, lastKnown, presentMax map[string]uint64, knownSegs map[string]map[uint64]struct{}) ([]*queue.SegmentTask, bool) {
	// Collect tasks from SegmentTemplate and SegmentList representations.
	tasks, truncated, listed := DiscoverTasks(p, w.cfg.Origin.SourceURL, w.channelID, now, lastKnown, presentMax, knownSegs)

	// Collect tasks from SegmentBase representations (requires sidx fetch).
	sbTasks, sbInits := w.discoverSegmentBaseTasks(ctx, p, w.cfg.Origin.SourceURL, now, lastKnown, presentMax, knownSegs)
	tasks = append(tasks, sbTasks...)
	shareASInits(p, tasks, listed, sbInits)

	// The broker is fed in presentation order rather than one representation
	// at a time. Discovery walks period → AdaptationSet → Representation, so
	// its natural output is every segment of the first representation, then
	// the next — and while the whole asset fits in the queue that does not
	// matter, because the broker is a priority queue and pops by segment
	// number anyway.
	//
	// A bounded queue removes that safety net: what has not been pushed
	// cannot be chosen, so a representation-at-a-time feed leaves the queue
	// holding only the first representation while the rest of the asset
	// waits. Audio, discovered last, would not start until the video was
	// nearly done — and with no audio to align against, the A/V barrier
	// publishes nothing, so an ingest that is visibly progressing stays
	// unplayable until the end.
	sort.SliceStable(tasks, func(i, j int) bool { return tasks[i].Priority < tasks[j].Priority })
	return tasks, truncated
}

// discoverSegmentBaseTasks fetches sidx boxes for all SegmentBase representations
// in the parsed MPD and returns one SegmentTask per subsegment, and the init
// of every addressable SegmentBase representation by AdaptationSet, including
// one whose index could not be read this pass (see DiscoverTasks).
func (w *Watcher) discoverSegmentBaseTasks(
	ctx context.Context,
	p *imdp.ParsedMPD,
	mpdURL string,
	now time.Time,
	lastKnown map[string]uint64,
	presentMax map[string]uint64,
	knownSegs map[string]map[uint64]struct{},
) ([]*queue.SegmentTask, InitLists) {
	var tasks []*queue.SegmentTask
	inits := InitLists{}
	deadline := liveDeadline(p, now)

	for _, period := range p.Periods {
		for _, as := range period.AdaptationSets {
			// As in DiscoverTasks, every task of the AdaptationSet locates
			// the init of each of its representations.
			asStart := len(tasks)
			var asInits []queue.InitRef

			for _, rep := range as.Representations {
				a := p.Addressing(mpdURL, period, as, rep)
				if a.Scheme() != imdp.SchemeBase {
					continue
				}
				idx, ok := a.Index()
				if !ok {
					slog.Warn("SegmentBase rep has no addressable index, skipping",
						"channel", w.channelID, "rep", rep.ID)
					continue
				}

				init, _ := a.Init()
				if init.Range == (imdp.ByteRange{}) {
					// No initRange specified: probe the first 64 KB of the file
					// to find the moov box boundaries, avoiding a full-file download.
					const initProbeSize = 65535
					probeData, err := w.fetchRange(ctx, init.URL, 0, initProbeSize)
					if err == nil {
						if s, e, ok := validate.FindMoovRange(probeData); ok {
							init.Range = imdp.ByteRange{Start: s, End: e}
						}
						// If moov extends beyond the probe window, leave the End at 0
						// so the fetcher falls back to a full-file download.
					}
				}

				// The init is listed even if the index below cannot be read:
				// the AdaptationSet is decided from every representation.
				asInits = append(asInits, queue.InitRef{
					RepID: rep.ID, InitURL: init.URL, InitRangeStart: init.Range.Start, InitRangeEnd: init.Range.End,
				})

				// Fetch the sidx bytes.
				data, err := w.fetchRange(ctx, idx.URL, idx.Range.Start, idx.Range.End)
				if err != nil {
					slog.Warn("SegmentBase sidx fetch failed",
						"channel", w.channelID,
						"rep", rep.ID,
						"url", idx.URL,
						"err", err,
					)
					continue
				}

				// Parse sidx to enumerate subsegments.
				segs, err := a.IndexedSegments(data)
				if err != nil {
					slog.Warn("SegmentBase sidx parse failed",
						"rep", rep.ID, "err", err)
					continue
				}

				rk := repKey(w.channelID, period.ID, as.ID, rep.ID)
				for _, seg := range segs {
					segNo := seg.Number
					if p.Type == imdp.PresentationDynamic &&
						!shouldFetchDynamicSegment(rk, segNo, lastKnown, presentMax, knownSegs) {
						continue
					}
					// Match SegmentTemplate/SegmentList scheduling: oldest
					// in-window segments are fetched first so they do not
					// disappear from the origin's DVR window.
					priority := int(segNo - 1)
					tasks = append(tasks, &queue.SegmentTask{
						ChannelID:      w.channelID,
						PeriodID:       period.ID,
						ASID:           as.ID,
						RepID:          rep.ID,
						MediaType:      string(as.MediaType),
						SegNo:          segNo,
						URL:            seg.Media.URL,
						RangeStart:     seg.Media.Range.Start,
						RangeEnd:       seg.Media.Range.End,
						InitURL:        init.URL,
						InitRangeStart: init.Range.Start,
						InitRangeEnd:   init.Range.End,
						FallbackURLs:   seg.Media.Fallbacks,
						Priority:       priority,
						Deadline:       deadline,
						Duration:       seg.Duration,
						Timescale:      seg.Timescale,
					})
				}
			}
			for _, t := range tasks[asStart:] {
				t.ASInits = asInits
			}
			if len(asInits) > 0 {
				inits[ASRef{PeriodID: period.ID, ASID: as.ID}] = asInits
			}
		}
	}
	return tasks, inits
}

func snapshotTrackedSegments(channelID string, ci *index.ChannelIndex) (map[string]uint64, map[string]map[uint64]struct{}) {
	maxByRep := make(map[string]uint64)
	segNosByRep := make(map[string]map[uint64]struct{})

	ci.ForEachRep(func(ref index.RepRef, rep *index.RepresentationState) {
		held := rep.Held()
		if len(held) == 0 || held[len(held)-1].SegNo == 0 {
			return
		}
		segNos := make(map[uint64]struct{}, len(held))
		for _, s := range held {
			segNos[s.SegNo] = struct{}{}
		}
		rk := repKey(channelID, ref.PeriodID, ref.ASID, ref.RepID)
		maxByRep[rk] = held[len(held)-1].SegNo
		segNosByRep[rk] = segNos
	})
	return maxByRep, segNosByRep
}

// fetchIndexes reads, for each of fs, the index of its representation, and
// the init's byte range where the MPD gives none. It is the only place
// planning reaches the origin. A failed index fetch is recorded in its
// result: the representation is skipped this pass, not fatal.
func (w *Watcher) fetchIndexes(ctx context.Context, fs []sidxFetch) map[string]sidxResult {
	out := make(map[string]sidxResult, len(fs))
	for _, f := range fs {
		res := sidxResult{init: f.init.Range}
		if f.probeInit {
			// No initRange specified: probe the first 64 KB of the file
			// to find the moov box boundaries, avoiding a full-file download.
			const initProbeSize = 65535
			probeData, err := w.fetchRange(ctx, f.init.URL, 0, initProbeSize)
			if err == nil {
				if s, e, ok := validate.FindMoovRange(probeData); ok {
					res.init = imdp.ByteRange{Start: s, End: e}
				}
				// If moov extends beyond the probe window, leave the End at 0
				// so the fetcher falls back to a full-file download.
			}
		}
		data, err := w.fetchRange(ctx, f.index.URL, f.index.Range.Start, f.index.Range.End)
		if err != nil {
			slog.Warn("SegmentBase sidx fetch failed",
				"channel", w.channelID,
				"rep", f.repKey,
				"url", f.index.URL,
				"err", err,
			)
			res.err = err
		} else {
			res.sidx = data
		}
		out[f.repKey] = res
	}
	return out
}

// fetchRange fetches a byte range from url using the watcher's HTTP client.
func (w *Watcher) fetchRange(ctx context.Context, url string, start, end uint64) ([]byte, error) {
	// The requested range bounds the read: an origin that ignores Range and
	// replies with the whole file must not be buffered whole.
	data, err := w.origin.GetRange(ctx, w.client, url, start, end, 0)
	if se := (*fetch.StatusError)(nil); errors.As(err, &se) {
		return nil, fmt.Errorf("HTTP %d fetching range from %s", se.Code, url)
	}
	return data, err
}
