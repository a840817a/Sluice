package dashingest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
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
	lk := make(map[string]uint64)
	for k, r := range readHoldings(channelID, ci, nil) {
		lk[k] = r.storedMax
	}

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
// again, as long as the MPD still lists it (holdings.wants).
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
	var stored holdings
	if w.ci != nil {
		stored = readHoldings(w.channelID, w.ci, nil)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, k := range repKeys {
		if held := stored[k].storedMax; held > 0 && held < w.lastKnown[k] {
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
	for _, t := range w.unstored(ctx, p, want) {
		if !w.broker.PushPreserving(ctx, t) {
			return
		}
	}
}

// Unstored returns the segment tasks MPD p lists for the representations
// repKeys name (queue.RepKey) that are not on disk but lie inside what the
// watcher's index holds, in presentation order. It enqueues nothing: it is
// how a channel that no longer ingests, a VOD, finds what to fetch for
// them, and it must never extend that VOD.
//
// Inside means that a segment's middle falls within the time its period's
// stored segments span, across every representation: a segment of one
// track can be missing at the end of a period whose other tracks reach
// further. p may be dynamic, a live channel's last MPD, which lists every
// segment up to now; the index bounds those to what the channel ingested.
func (w *Watcher) Unstored(ctx context.Context, p *imdp.ParsedMPD, repKeys []string) []*queue.SegmentTask {
	want := make(map[string]bool, len(repKeys))
	for _, k := range repKeys {
		want[k] = true
	}
	held := heldExtents(w.ci)
	return slices.DeleteFunc(w.unstored(ctx, p, want), func(t *queue.SegmentTask) bool {
		e, ok := held[t.PeriodID]
		if !ok || t.Timescale == 0 {
			return true
		}
		mid := (float64(t.Start) + float64(t.Duration)/2) / float64(t.Timescale)
		return mid < e.start || mid >= e.end
	})
}

// extent is a span of media time, in seconds.
type extent struct{ start, end float64 }

// heldExtents returns, per period ID, the span of media time every segment
// ci holds there covers, whatever its status.
func heldExtents(ci *index.ChannelIndex) map[string]extent {
	out := make(map[string]extent)
	if ci == nil {
		return out
	}
	ci.ForEachRep(func(ref index.RepRef, rep *index.RepresentationState) {
		for _, s := range rep.Held() {
			start, end := s.StartSec(), s.EndSec()
			e, ok := out[ref.PeriodID]
			if !ok {
				e = extent{start, end}
			}
			e.start, e.end = min(e.start, start), max(e.end, end)
			out[ref.PeriodID] = e
		}
	})
	return out
}

func (w *Watcher) unstored(ctx context.Context, p *imdp.ParsedMPD, want map[string]bool) []*queue.SegmentTask {
	var out []*queue.SegmentTask
	for _, t := range w.discoverTasks(ctx, p, time.Now(), nil).tasks {
		if !want[t.RepKey()] {
			continue
		}
		loc := store.RepLocation{DataDir: w.cfg.Store.DataDir, ChannelID: w.channelID,
			PeriodID: t.PeriodID, MediaType: t.MediaType, ASID: t.ASID, RepID: t.RepID}
		if !store.SegmentOnDisk(loc.Dir(), t.SegNo) {
			out = append(out, t)
		}
	}
	return out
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

	w.mu.Lock()
	first := w.firstMPD
	w.firstMPD = nil
	enqueued := make(map[string]uint64, len(w.lastKnown))
	for k, v := range w.lastKnown {
		enqueued[k] = v
	}
	w.mu.Unlock()
	// What the gateway holds or has queued for a representation, from which
	// Accept starts a restart period (ADR-0007). It reads only copies:
	// Accept must not take w.mu.
	held := readHoldings(w.channelID, w.ci, enqueued)
	p := w.desc.Accept(raw, origin, held.top, now)
	if first != nil {
		first()
	}

	pl := w.discoverTasks(ctx, p, now, held)

	// A static MPD names its whole asset in one pass, and static discovery does
	// not filter out what is already on disk, so the task count here is the
	// channel's complete segment count — the only honest denominator for a
	// download bar. A dynamic MPD deliberately gets none: a live stream has no
	// total, and inventing one is the bug this reporting replaces.
	if p.Type == imdp.PresentationStatic {
		w.prog.SetExpectedTotal(pl.total)
		if pl.capped {
			w.prog.MarkCapped()
		}
	}

	// Fed in presentation order, as planMPD returns them, so a bounded
	// queue holds every representation's next segments.
	for _, t := range pl.tasks {
		if p.Type == imdp.PresentationStatic {
			if !w.broker.PushPreserving(ctx, t) {
				return // context cancelled mid-enumeration; Run reports it
			}
		} else {
			w.broker.Push(t)
		}
		// Update lastKnown using the same rep-level key format as planMPD.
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

// discoverTasks plans the segment tasks p lists, of every addressing scheme,
// reading the SegmentBase representations' indexes from the origin. held
// filters a dynamic MPD's segments as planMPD describes.
func (w *Watcher) discoverTasks(ctx context.Context, p *imdp.ParsedMPD, now time.Time, held holdings) plan {
	mpdURL := w.cfg.Origin.SourceURL
	return planMPD(planInput{
		mpd:       p,
		mpdURL:    mpdURL,
		channelID: w.channelID,
		held:      held,
		now:       now,
		indexes:   w.fetchIndexes(ctx, segmentBaseFetches(p, mpdURL, w.channelID)),
	})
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
