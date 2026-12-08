package channel

import (
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/a840817a/sluice/internal/metrics"
)

// lowSpaceState is where the data directory's free space stands.
type lowSpaceState int

const (
	// lowSpaceOK: free space is at or above the warn level.
	lowSpaceOK lowSpaceState = iota
	// lowSpaceWarn: below the warn level; the operator is told.
	lowSpaceWarn
	// lowSpaceHeld: below the stop level, and not yet back to twice it. Every
	// ingesting channel takes no segment, so that a full disk is never what
	// ends a write.
	lowSpaceHeld
)

func (s lowSpaceState) String() string {
	switch s {
	case lowSpaceWarn:
		return "warn"
	case lowSpaceHeld:
		return "held"
	}
	return "ok"
}

// lowSpaceHold owns the low-space state: it is told each reading of the data
// directory's free space and says whether ingest is held. The state is a
// function of the readings alone, so a channel asks Held instead of being
// told; one that starts during a hold is held from its first task.
//
// The table, with warn and stop each possibly off (0):
//
//	reading failed                  state unchanged, logged once per streak
//	first reading with a total      warns once if stop > 0 and total < 2 x stop
//	                                (a hold there could not end); no state change
//	ok or warn, free < stop         held
//	ok, free < warn                 warn
//	warn, free >= warn              ok
//	held, free >= 2 x stop          warn if free < warn, else ok
//
// A hold ends at twice the stop level so that a disk hovering at the level
// does not start and stop ingest on every reading.
type lowSpaceHold struct {
	warn, stop uint64

	// held is state == lowSpaceHeld, readable without mu: every worker of
	// every ingesting channel asks it between tasks.
	held atomic.Bool

	mu    sync.Mutex
	state lowSpaceState
	since time.Time
	// free is the last reading that succeeded; 0 before the first.
	free uint64
	// failureLogged is whether the current streak of failed readings has
	// already been logged; a successful reading ends the streak.
	failureLogged bool
	// smallWarned is whether the warning that the filesystem is too small for
	// a hold to end has been given; it is given at most once per process.
	smallWarned bool
}

// newLowSpaceHold returns a hold that starts in the ok state and so holds
// nothing until a reading says so.
func newLowSpaceHold(warn, stop uint64) *lowSpaceHold {
	metrics.DataDirLowSpaceThresholdBytes.WithLabelValues("warn").Set(float64(warn))
	metrics.DataDirLowSpaceThresholdBytes.WithLabelValues("stop").Set(float64(stop))
	metrics.DataDirLowSpaceState.Set(float64(lowSpaceOK))
	return &lowSpaceHold{warn: warn, stop: stop}
}

// resumeAt is the free space at which a hold ends: twice the stop level.
func (h *lowSpaceHold) resumeAt() uint64 {
	if h.stop > ^uint64(0)/2 {
		return ^uint64(0)
	}
	return 2 * h.stop
}

// Held reports whether ingest is held.
func (h *lowSpaceHold) Held() bool { return h.held.Load() }

// Observe takes one reading of the free space and the filesystem's total size.
// A failed one changes nothing; a hold is kept rather than guessing the disk
// has room. Either way it is logged once per streak of failed readings, unless
// both levels are off. A total of 0 is unknown. The first successful reading
// that knows the total warns, once, if the filesystem is smaller than the
// resume level, since a hold there could never end by itself.
func (h *lowSpaceHold) Observe(free, total uint64, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err != nil {
		if !h.failureLogged && (h.warn > 0 || h.stop > 0) {
			h.failureLogged = true
			if h.state == lowSpaceHeld {
				slog.Warn("free disk space unknown; ingest stays held", "err", err)
			} else {
				slog.Warn("free disk space unknown; low-space protection is off until it can be read", "err", err)
			}
		}
		return
	}
	h.free = free
	h.failureLogged = false
	h.warnIfTooSmall(total)
	next := h.next(free)
	if next == h.state {
		return
	}
	prev := h.state
	h.state, h.since = next, time.Now()
	h.held.Store(next == lowSpaceHeld)
	metrics.DataDirLowSpaceState.Set(float64(next))
	h.logTransition(prev, next, free)
}

// warnIfTooSmall gives the small-filesystem warning, once. mu is held.
func (h *lowSpaceHold) warnIfTooSmall(total uint64) {
	if h.smallWarned || total == 0 {
		return
	}
	h.smallWarned = true
	// With stop off the resume level is 0, so no total is below it.
	if total >= h.resumeAt() {
		return
	}
	slog.Warn("filesystem is smaller than twice store.low_space.stop; once ingest is held it could not end by itself on this filesystem, so lower store.low_space.stop or use a larger filesystem",
		"total_bytes", total, "threshold_bytes", h.stop, "resume_at_bytes", h.resumeAt())
}

// next is the state free leads to from the current one.
func (h *lowSpaceHold) next(free uint64) lowSpaceState {
	if h.state == lowSpaceHeld && free < h.resumeAt() {
		return lowSpaceHeld
	}
	switch {
	case h.state != lowSpaceHeld && h.stop > 0 && free < h.stop:
		return lowSpaceHeld
	case h.warn > 0 && free < h.warn:
		return lowSpaceWarn
	}
	return lowSpaceOK
}

func (h *lowSpaceHold) logTransition(prev, next lowSpaceState, free uint64) {
	switch next {
	case lowSpaceHeld:
		slog.Warn("free disk space below the stop level; ingest held until it recovers",
			"free_bytes", free, "threshold_bytes", h.stop, "resume_at_bytes", h.resumeAt())
	case lowSpaceWarn:
		if prev == lowSpaceHeld {
			slog.Info("free disk space recovered; ingest resumes, still below the warn level",
				"free_bytes", free, "threshold_bytes", h.resumeAt())
			return
		}
		slog.Warn("free disk space below the warn level",
			"free_bytes", free, "threshold_bytes", h.warn)
	default:
		threshold := h.warn
		if prev == lowSpaceHeld {
			threshold = h.resumeAt()
		}
		slog.Info("free disk space recovered",
			"free_bytes", free, "threshold_bytes", threshold, "was", prev.String())
	}
}

// lowSpaceReport is the hold's state as the admin API and the channel status
// report it.
type lowSpaceReport struct {
	State lowSpaceState
	// Since is when State began; zero while it is ok.
	Since time.Time
	// Free is the last free space read; 0 before the first reading.
	Free                 uint64
	WarnBytes, StopBytes uint64
	ResumeAtBytes        uint64
}

// Report returns the hold's state now.
func (h *lowSpaceHold) Report() lowSpaceReport {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := lowSpaceReport{
		State:         h.state,
		Free:          h.free,
		WarnBytes:     h.warn,
		StopBytes:     h.stop,
		ResumeAtBytes: h.resumeAt(),
	}
	if h.state != lowSpaceOK {
		r.Since = h.since
	}
	return r
}
