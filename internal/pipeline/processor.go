package pipeline

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/fetch"
	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/metrics"
	"github.com/a840817a/sluice/internal/progress"
	"github.com/a840817a/sluice/internal/queue"
)

// keyFetchTimeout bounds a content-key request made while processing a segment.
const keyFetchTimeout = 15 * time.Second

// sidecarCompactEvery is how many appends to a representation's metadata file
// pass before it is rewritten. Large enough that compaction is rare, small
// enough that the file cannot grow without bound between restarts.
const sidecarCompactEvery = 2000

// Usage is told how many bytes of media a channel's directory gains and loses.
// A Processor calls it from its own goroutine.
type Usage interface {
	// Gained reports a segment file written, n bytes long.
	Gained(n int64)
	// Lost reports a segment file removed, which was n bytes long.
	Lost(n int64)
}

// KeyFetcher supplies AES-128 content keys for segments that must be decrypted
// during ingest. It is nil for channels that never need one.
type KeyFetcher interface {
	Get(ctx context.Context, uri string) ([]byte, error)
}

// Processor drains fetch results: it retries failed fetches, hands fetched
// segments to its Intake, and records what became of them.
type Processor struct {
	cfg       config.Config
	ci        *index.ChannelIndex
	broker    *queue.Broker
	channelID string
	intake    *Intake
	inits     *initPreparer
	// keyCtx roots every content-key request in the channel's lifetime. It is
	// replaced by Run with the context the channel was started under; the
	// Background default only applies to a Processor driven directly by a test.
	keyCtx context.Context
	// prog records ingest progress for the admin UI. Nil is valid and means
	// "record nothing" — every Counters method tolerates a nil receiver.
	prog *progress.Counters
	// usage is told the bytes of each new segment written. Nil is valid.
	usage Usage
	// exclusive carries Exclusive's work to Run, and stopped is closed when
	// Run returns.
	exclusive chan exclusiveWork
	stopped   chan struct{}
}

// ErrStopped is Exclusive's error once the processor has stopped.
var ErrStopped = errors.New("processor stopped")

// Exclusive runs fn on the goroutine that stores and expires media, between
// two segments, so nothing the processor writes or removes changes while it
// runs; init preparation is not covered. It returns fn's error, ErrStopped
// once Run has returned or is returning, or ctx's error if ctx ends before
// fn starts. Before Run starts it waits.
func (p *Processor) Exclusive(ctx context.Context, fn func() error) error {
	done := make(chan error, 1)
	select {
	case p.exclusive <- exclusiveWork{fn: fn, done: done}:
		return <-done
	case <-p.stopped:
		return ErrStopped
	case <-ctx.Done():
		return ctx.Err()
	}
}

// SetProgress attaches the channel's progress counters. Must be called before Run.
func (p *Processor) SetProgress(c *progress.Counters) {
	p.prog = c
	p.inits.prog = c
}

// SetUsage sets who is told the bytes of the segments the processor writes
// and expires; without it, no one is. Must be called before Run.
func (p *Processor) SetUsage(u Usage) {
	p.usage = u
	p.intake.usage = u
}

// NewProcessor creates a Processor.
func NewProcessor(cfg config.Config, channelID string, ci *index.ChannelIndex, broker *queue.Broker) *Processor {
	inits := newInitPreparer(cfg, ci)
	return &Processor{
		cfg:       cfg,
		ci:        ci,
		broker:    broker,
		channelID: channelID,
		intake:    newIntake(cfg, channelID, ci, inits),
		inits:     inits,
		keyCtx:    context.Background(),
		exclusive: make(chan exclusiveWork),
		stopped:   make(chan struct{}),
	}
}

// SetProtection sets what the channel's key mode does to the segments and
// inits it stores; without it they are stored as fetched (Clear). Must be
// called before Run.
func (p *Processor) SetProtection(pr Protection) { p.inits.protection = pr }

// Run starts consuming Results from pool until ctx is cancelled.
//
// It does not return until the key warming its protection started has
// finished, so a caller that cancels ctx and waits for Run knows nothing is
// still writing to the channel's key cache.
func (p *Processor) Run(ctx context.Context, pool *fetch.Pool) {
	// The depth gauge is per channel; do not leave a series behind for a
	// channel that is no longer running.
	defer metrics.BrokerDepth.DeleteLabelValues(p.channelID)
	p.keyCtx = ctx
	p.inits.download = pool.Fetcher()
	defer close(p.stopped)
	defer p.inits.protection.wait()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	gate := initGate{
		limit:    p.cfg.Worker.FetchWorkers,
		initPath: func(task *queue.SegmentTask) string { return p.intake.location(task).InitPath() },
		prepare: func(ctx context.Context, task *queue.SegmentTask, path string) error {
			_, err := p.inits.prepare(ctx, task, path)
			return err
		},
		deliver: p.handle,
		abandon: func(res fetch.Result, err error) {
			p.prog.RecordSegmentError(StageInit, err.Error(), res.Task.RepID, res.Task.SegNo)
			slog.Warn("segment abandoned: init is not ready", "rep", res.Task.RepID, "seg", res.Task.SegNo, "err", err)
			p.inits.protection.Abandoned(res.Task, res.Data, err)
		},
		now:       time.Now,
		tick:      ticker.C,
		exclusive: p.exclusive,
	}
	gate.keyEpoch = p.inits.protection.KeyEpoch
	gate.run(ctx, pool.Results())
}

func (p *Processor) handle(res fetch.Result) {
	// Keep queue-depth gauge current each time a result is drained.
	metrics.BrokerDepth.WithLabelValues(p.channelID).Set(float64(p.broker.Len()))
	task := res.Task
	if res.Err != nil {
		slog.Warn("fetch error",
			"rep", task.RepID,
			"seg", task.SegNo,
			"url", task.URL,
			"err", res.Err,
		)
		metrics.SegmentsFetched.WithLabelValues(p.channelID, "error").Inc()
		p.prog.RecordSegmentError("fetch", res.Err.Error(), task.RepID, task.SegNo)
		switch res.StatusCode {
		case http.StatusGone: // 410: segment permanently unavailable, drop without retry.
			return
		case http.StatusTooEarly: // 425: segment not yet available, retry quickly without CDN rotation.
			res.Attempt.Retry(p.cfg.Worker.MaxRetriesStatic, 500*time.Millisecond)
			return
		}
		// Default: rotate to next CDN before requeueing (multi-BaseURL fallback).
		if len(task.FallbackURLs) > 0 {
			task.URL, task.FallbackURLs = task.FallbackURLs[0],
				append(task.FallbackURLs[1:], task.URL)
		}
		// Requeue for retry if within deadline and retry budget.
		res.Attempt.Retry(p.cfg.Worker.MaxRetriesStatic, 2*time.Second)
		return
	}

	out := p.intake.Store(p.keyCtx, task, res.Data)
	if !out.Stored {
		switch out.Stage {
		case StageDecrypt:
			metrics.SegmentsFetched.WithLabelValues(p.channelID, "decrypt_error").Inc()
		case StageWrite:
			metrics.SegmentsFetched.WithLabelValues(p.channelID, "write_error").Inc()
		}
		p.prog.RecordSegmentError(out.Stage, out.Err.Error(), task.RepID, task.SegNo)
		if out.Retry {
			res.Attempt.Retry(p.cfg.Worker.MaxRetriesStatic, time.Second)
		}
		return
	}
	metrics.SegmentsFetched.WithLabelValues(p.channelID, "ok").Inc()
	// Count the segment only if this number was not already tracked, so a
	// download bar cannot climb past its own total.
	if out.New {
		p.prog.AddStored(1, uint64(out.Bytes))
		if p.usage != nil {
			p.usage.Gained(int64(out.Bytes))
		}
	}
	if out.Published > 0 {
		metrics.SegmentsPublished.WithLabelValues(p.channelID, task.MediaType).Add(float64(out.Published))
	}
}
