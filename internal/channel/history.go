package channel

// The trimmer of a channel whose history is limited: it deletes the oldest
// segments of each Representation once they are older than history_max_age
// or the channel's media is over history_max_bytes.

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	gocfg "github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/diskusage"
	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/pipeline"
	"github.com/a840817a/sluice/internal/store"
)

// historyPassInterval is how often a trimmer plans a pass.
const historyPassInterval = time.Minute

// historyStepFiles is how many segment files one step deletes at most. A
// step holds the channel's processor, and so its ingest, while it runs.
const historyStepFiles = 2000

// historyUsage is what the trimmer reads of the disk usage tracker: the last
// walk of the channel's directory, and a way to ask for a new one.
type historyUsage interface {
	Measured(name string) (diskusage.Measured, bool)
	Request(name string)
}

// historyListing is what the origin lists now. order is the listed periods
// in timeline order; ok is false while the trimmer must not run at all (a
// DASH channel before its runtime accepted an MPD).
type historyListing struct {
	order []string
	ok    bool
}

func (l historyListing) has(id string) bool { return slices.Contains(l.order, id) }

// historyTrimmer deletes the oldest stored segments of one Live runtime of a
// channel whose resolved history is limited (planCut decides what). It is the
// only owner of that deletion, beside the mode machine and the low-space
// hold (ADR-0015).
//
// Lifetime: Manager.start builds one for a Live runtime of a limited channel;
// launchIngest runs it in rt.wg on the lifecycle context. It ends when that
// context ends, when the channel leaves Live (it never comes back within one
// runtime: a channel restored to live gets a new runtime, and so a new
// trimmer), or when the processor has stopped.
//
// A pass plans with no lock held and then applies the plan in steps, each on
// the processor's goroutine (Processor.Exclusive), so nothing the processor
// writes or removes changes during a step. A step checks the mode first, so a
// VOD transition claimed between two steps stops the pass; the transition
// then joins the processor, which waits for a step that already started.
type historyTrimmer struct {
	id      string
	dataDir string
	hist    gocfg.HistoryConfig
	// floor is the live window's span: no Representation loses its newest
	// floor of media.
	floor time.Duration

	ci        *index.ChannelIndex
	mode      func() ChannelMode
	listing   func() historyListing
	exclusive func(ctx context.Context, fn func() error) error
	// trimmed tells the withheld registry of a DASH decrypt channel that
	// history was trimmed; nil for every other channel.
	trimmed func(retainedSince func(periodID string) (float64, bool))
	usage   historyUsage
	lost    func(size int64)

	// now reads the clock that ages segment files; tests replace it.
	now   func() time.Time
	lstat func(string) (fs.FileInfo, error)
	// removeFiles is store.RemoveFiles; tests watch what it is given.
	removeFiles func(paths []string, lost func(size int64))
	// stepFiles is historyStepFiles; tests lower it.
	stepFiles int
	interval  time.Duration

	// passMu keeps passes apart; it guards the fields below it.
	passMu sync.Mutex
	// walkAsked is whether a walk was asked for since the last figure the
	// byte rule could use, and askedOver the WalkStart of the figure that
	// was unusable then: a newer figure that is unusable too asks again.
	walkAsked bool
	askedOver time.Time
	// untimedWarned names the Representations already logged as having
	// no media time to trim by.
	untimedWarned map[index.RepRef]bool
	// aheadWarned names the Representations already logged as holding
	// segments past the age limit back because they run ahead of the
	// reference track's timestamps.
	aheadWarned map[index.RepRef]bool

	mu           sync.Mutex
	trimmedFiles int64
	trimmedBytes int64
	lastTrimmed  time.Time
	overLimit    bool
}

// newHistoryTrimmer returns the trimmer of rt, a Live runtime of a channel
// whose resolved history is limited, or nil for any other runtime.
func (m *Manager) newHistoryTrimmer(rt *channelRuntime) *historyTrimmer {
	if rt.history.History != gocfg.HistoryLimited || rt.processor == nil {
		return nil
	}
	floor := index.Window{Depth: m.gwCfg.Window.Depth, SafeEdge: m.gwCfg.Window.SafeEdgeBuffer}.Span()
	h := &historyTrimmer{
		id:          rt.ID,
		dataDir:     m.gwCfg.Store.DataDir,
		hist:        rt.history,
		floor:       floor,
		ci:          rt.liveIndex,
		mode:        rt.Mode,
		listing:     rt.historyListing,
		exclusive:   rt.processor.Exclusive,
		usage:       m.usage,
		lost:        m.usage.Meter(rt.ID).Lost,
		now:         time.Now,
		lstat:       os.Lstat,
		removeFiles: store.RemoveFiles,
		stepFiles:   historyStepFiles,
		interval:    historyPassInterval,
	}
	if rt.decrypt != nil {
		h.trimmed = rt.decrypt.Trimmed
	}
	if rt.history.MaxBytesValue > 0 {
		// The rebuild that built this runtime's index removed temp files
		// without reporting them lost, and a figure from before may count
		// them: the byte rule waits for a walk begun from here.
		h.askWalk()
	}
	if age := rt.history.MaxAgeDuration; age > 0 && age < floor {
		slog.Warn("history_max_age is shorter than the live window span; the span applies instead",
			"id", rt.ID, "max_age", age, "window_span", floor)
	}
	return h
}

// historyListing is what rt's origin lists now: for DASH, the periods of the
// MPD this runtime last accepted, in document order, and nothing at all
// before the first; for HLS, every period at or above the lowest one any
// variant still writes, the gateway's own numbers.
func (rt *channelRuntime) historyListing() historyListing {
	if rt.watcher != nil {
		live := rt.watcher.Description().Live()
		if live == nil {
			return historyListing{}
		}
		order := make([]string, 0, len(live.Periods))
		for _, p := range live.Periods {
			order = append(order, p.ID)
		}
		return historyListing{order: order, ok: true}
	}
	if rt.hls == nil {
		return historyListing{}
	}
	lowest := rt.hls.LowestWritingPeriod()
	var order []string
	for _, id := range rt.liveIndex.PeriodIDs() {
		if n, err := strconv.Atoi(id); err != nil || n >= lowest {
			order = append(order, id)
		}
	}
	if !slices.Contains(order, strconv.Itoa(lowest)) {
		order = append(order, strconv.Itoa(lowest))
	}
	return historyListing{order: index.OrderPeriodIDs(order, nil), ok: true}
}

// run plans a pass every interval until ctx ends, the channel leaves Live,
// or the processor stops. A pass applies its whole plan, step after step, so
// none is left for the next.
func (h *historyTrimmer) run(ctx context.Context) {
	t := time.NewTicker(h.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if h.mode() != ModeLive {
			return
		}
		if err := h.pass(ctx); err != nil {
			if !errors.Is(err, pipeline.ErrStopped) && ctx.Err() == nil {
				slog.Warn("history trim failed", "id", h.id, "err", err)
			}
			if errors.Is(err, pipeline.ErrStopped) || ctx.Err() != nil {
				return
			}
		}
	}
}

// trimSeg is one stored segment as a step deletes it.
type trimSeg struct {
	segNo   uint64
	path    string
	inIndex bool
}

// trimRep is one Representation of the index, its segments as planCut sees
// them and as a step deletes them, in the same order.
type trimRep struct {
	ref  index.RepRef
	dir  string
	cut  cutRep
	segs []trimSeg
}

// trimPeriod is one period of the index.
type trimPeriod struct {
	id string
	// listed is whether planCut takes the period as listed: the origin
	// lists it, or it is promoted.
	listed bool
	// promoted is whether the origin does not list it but its newest file
	// is no older than the newest of the oldest listed period with files
	// (or no listed period has files): a stale listing may omit the
	// current period, which must not then go as the oldest.
	promoted bool
	reps     []trimRep
	// newest is the modification time of its newest segment file, which
	// orders unlisted and promoted periods.
	newest time.Time
}

// passResult is what one pass deleted.
type passResult struct {
	files, bytes int64
	periods      int
	rule         string
}

// pass plans once and applies the plan in steps. It deletes nothing unless
// the channel is Live and, for DASH, this runtime has accepted an MPD.
func (h *historyTrimmer) pass(ctx context.Context) error {
	h.passMu.Lock()
	defer h.passMu.Unlock()
	if h.mode() != ModeLive {
		return nil
	}
	listing := h.listing()
	if !listing.ok {
		return nil
	}
	excess, byteRule := h.byteExcess()
	periods, asListed, err := h.gather(ctx, listing)
	if err != nil || len(periods) == 0 {
		return err
	}
	in := cutInput{
		Periods: make([]cutPeriod, len(periods)),
		MaxAge:  h.hist.MaxAgeDuration,
		Floor:   h.floor,
		Now:     h.now(),
	}
	for p, tp := range periods {
		in.Periods[p] = cutPeriod{Listed: tp.listed, Reps: make([]cutRep, len(tp.reps))}
		for x, r := range tp.reps {
			in.Periods[p].Reps[x] = r.cut
			h.warnUntimed(r)
		}
	}
	if err := h.stat(ctx, periods, in, excess > 0); err != nil {
		return err
	}
	plan, rule := planBoth(in, periods, asListed), "age"
	if excess > 0 {
		byAge := planned(plan)
		in.Excess = excess
		plan = planBoth(in, periods, asListed)
		switch {
		case byAge == 0:
			rule = "bytes"
		case byAge < planned(plan):
			rule = "age+bytes"
		}
	}
	if byteRule {
		h.setOverLimit(plan.OverLimit)
	}
	h.warnAhead(periods, plan)
	res, err := h.apply(ctx, periods, plan)
	if res.files > 0 || res.periods > 0 {
		res.rule = rule
		slog.Info("trimmed history", "id", h.id, "files", res.files, "bytes", res.bytes,
			"periods_removed", res.periods, "rule", res.rule)
	}
	return err
}

// planBoth is planCut of in, the periods in gather's order. With promoted
// periods it also plans the order the origin's listing gives, asListed
// (indexes into periods, promoted periods unlisted and oldest by mtime),
// and keeps per Representation the shorter prefix: whichever order is
// wrong, neither its oldest listed period nor a promoted one loses more
// than the other order allows.
func planBoth(in cutInput, periods []*trimPeriod, asListed []int) cutPlan {
	plan := planCut(in)
	if asListed == nil {
		return plan
	}
	alt := in
	alt.Periods = make([]cutPeriod, len(asListed))
	for k, p := range asListed {
		alt.Periods[k] = in.Periods[p]
		alt.Periods[k].Listed = !periods[p].promoted
	}
	// HeldBack stays the gather order's: the shorter prefix below comes
	// from a stale listing, not from a rep's timestamps.
	other := planCut(alt)
	for k, p := range asListed {
		pc := &plan.Periods[p]
		for x := range pc.Delete {
			pc.Delete[x] = min(pc.Delete[x], other.Periods[k].Delete[x])
		}
		pc.Whole = pc.Whole && other.Periods[k].Whole
	}
	return plan
}

// warnUntimed logs once per runtime a Representation whose held segments
// count no media time (no duration in the index, e.g. a DASH SegmentList that
// has no @duration): planCut ages it only by the periods after it, so in the
// newest period it is never trimmed.
func (h *historyTrimmer) warnUntimed(r trimRep) {
	held := false
	for _, s := range r.cut.Segs {
		held = held || s.InIndex
	}
	if !held || h.untimedWarned[r.ref] {
		return
	}
	for _, d := range segDurations(r.cut.Segs) {
		if d > 0 {
			return
		}
	}
	if h.untimedWarned == nil {
		h.untimedWarned = make(map[index.RepRef]bool)
	}
	h.untimedWarned[r.ref] = true
	slog.Warn("history trim: representation has no segment durations, so the history limits cannot trim it",
		"id", h.id, "period", r.ref.PeriodID, "as", r.ref.ASID, "rep", r.ref.RepID)
}

// warnAhead logs once per runtime a Representation that keeps segments past
// the age limit, old enough to go, only because their timestamps run ahead
// of the reference track's (plan's HeldBack). Two healthy tracks' segment
// boundaries never line up: a healthy track holds back its end lead (up to
// one segment) + the cut's shortfall (under a reference segment) + the
// straddler (one of its own). It warns only past twice a reference segment
// plus one of its own, margin for uneven segments. held_back stays the count.
func (h *historyTrimmer) warnAhead(periods []*trimPeriod, plan cutPlan) {
	for p, pc := range plan.Periods {
		reps := periods[p].reps
		cuts := make([]cutRep, len(reps))
		for x, r := range reps {
			cuts[x] = r.cut
		}
		ref := referenceRep(cuts)
		for x, held := range pc.HeldBack {
			r := reps[x].ref
			if held == 0 || ref < 0 || h.aheadWarned[r] {
				continue
			}
			segs := reps[x].cut.Segs
			dur := segDurations(segs)
			var media float64
			for i := pc.Delete[x]; i < pc.reach[x]; i++ {
				if segs[i].Timed {
					media += dur[i]
				}
			}
			if media <= 2*(typicalDuration(reps[ref].cut.Segs)+typicalDuration(segs)) {
				continue
			}
			if h.aheadWarned == nil {
				h.aheadWarned = make(map[index.RepRef]bool)
			}
			h.aheadWarned[r] = true
			slog.Warn("history trim: representation is ahead of the reference track's timestamps, so segments past the age limit are kept",
				"id", h.id, "period", r.PeriodID, "as", r.ASID, "rep", r.RepID, "held_back", held)
		}
	}
}

// typicalDuration is the lower median of segs' believed positive durations,
// 0 when there is none.
func typicalDuration(segs []cutSeg) float64 {
	var positive []float64
	for _, d := range segDurations(segs) {
		if d > 0 {
			positive = append(positive, d)
		}
	}
	if len(positive) == 0 {
		return 0
	}
	slices.Sort(positive)
	return positive[(len(positive)-1)/2]
}

// planned is how many segments plan deletes.
func planned(plan cutPlan) int {
	n := 0
	for _, p := range plan.Periods {
		for _, d := range p.Delete {
			n += d
		}
	}
	return n
}

// byteExcess is how many bytes the channel's media is over history_max_bytes
// by the tracker's figure, and whether that figure may be used at all: not
// before a first walk, nor when the tracker says it is Overlapped (it may
// count bytes already deleted). Then it asks for one walk, and again only
// once a newer figure is unusable too. A usable figure is the walk's moved by
// every segment written and removed since, so passes in a row at the limit
// each cut only what was stored in between, and ask for no walk.
func (h *historyTrimmer) byteExcess() (excess int64, ok bool) {
	limit := h.hist.MaxBytesValue
	if limit == 0 {
		return 0, false
	}
	m, walked := h.usage.Measured(h.id)
	if !walked || m.Overlapped {
		if !h.walkAsked || (walked && !m.WalkStart.Equal(h.askedOver)) {
			h.askWalk()
		}
		return 0, false
	}
	h.walkAsked = false
	media := m.Data - m.Staging
	if limit >= math.MaxInt64 || media <= int64(limit) {
		return 0, true
	}
	return media - int64(limit), true
}

// askWalk asks the tracker for a walk of the channel, remembering which
// figure it found unusable.
func (h *historyTrimmer) askWalk() {
	m, _ := h.usage.Measured(h.id)
	h.walkAsked, h.askedOver = true, m.WalkStart
	h.usage.Request(h.id)
}

func (h *historyTrimmer) setOverLimit(over bool) {
	h.mu.Lock()
	was := h.overLimit
	h.overLimit = over
	h.mu.Unlock()
	if over && !was {
		slog.Warn("history is over history_max_bytes, and what is over lies inside the live window, which is never trimmed",
			"id", h.id, "max_bytes", h.hist.MaxBytesValue)
	}
}

// gather reads the index and the disk into periods in timeline order:
// unlisted periods first, ordered by the age of their newest segment file
// (period IDs say nothing about age), then the listed ones in the origin's
// order, then the promoted ones by the age of their newest file. A period
// the origin does not list is promoted unless its newest file is older than
// the newest of the oldest listed period that has files. asListed is nil
// with no promoted period; else it is the order the listing alone gives
// (every unlisted period first, by mtime), as indexes into periods. Segment
// files the index lacks join a Representation the index holds as untimed.
// Nothing is stat'ed yet but each period's newest file. It checks ctx before
// each Representation, so Stop never waits on a long plan.
func (h *historyTrimmer) gather(ctx context.Context, listing historyListing) (periods []*trimPeriod, asListed []int, err error) {
	type held struct {
		ref index.RepRef
		rep *index.RepresentationState
	}
	byPeriod := make(map[string][]held)
	h.ci.ForEachRep(func(ref index.RepRef, rep *index.RepresentationState) {
		byPeriod[ref.PeriodID] = append(byPeriod[ref.PeriodID], held{ref, rep})
	})
	var unlisted, listed []*trimPeriod
	for id, reps := range byPeriod {
		slices.SortFunc(reps, func(a, b held) int {
			if c := compareNumeric(a.ref.ASID, b.ref.ASID); c != 0 {
				return c
			}
			return cmp.Compare(a.ref.RepID, b.ref.RepID)
		})
		tp := &trimPeriod{id: id, listed: listing.has(id)}
		for _, r := range reps {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			tp.reps = append(tp.reps, h.gatherRep(r.ref, r.rep))
		}
		if tp.newest, err = h.newestFile(ctx, tp); err != nil {
			return nil, nil, err
		}
		if tp.listed {
			listed = append(listed, tp)
		} else {
			unlisted = append(unlisted, tp)
		}
	}
	unlistedIDs := make([]string, len(unlisted))
	for i, tp := range unlisted {
		unlistedIDs[i] = tp.id
	}
	byID := index.OrderPeriodIDs(unlistedIDs, nil)
	slices.SortFunc(unlisted, func(a, b *trimPeriod) int {
		if c := a.newest.Compare(b.newest); c != 0 {
			return c
		}
		return slices.Index(byID, a.id) - slices.Index(byID, b.id)
	})
	slices.SortFunc(listed, func(a, b *trimPeriod) int {
		return slices.Index(listing.order, a.id) - slices.Index(listing.order, b.id)
	})
	var bound time.Time
	for _, tp := range listed {
		if !tp.newest.IsZero() {
			bound = tp.newest
			break
		}
	}
	var older, promoted []*trimPeriod
	for _, tp := range unlisted {
		if !bound.IsZero() && tp.newest.Before(bound) {
			older = append(older, tp)
		} else {
			tp.listed, tp.promoted = true, true
			promoted = append(promoted, tp)
		}
	}
	periods = slices.Concat(older, listed, promoted)
	if len(promoted) == 0 {
		return periods, nil, nil
	}
	at := make(map[*trimPeriod]int, len(periods))
	for i, tp := range periods {
		at[tp] = i
	}
	for _, tp := range slices.Concat(unlisted, listed) {
		asListed = append(asListed, at[tp])
	}
	return periods, asListed, nil
}

// compareNumeric orders decimal IDs by value and anything else after them,
// by text.
func compareNumeric(a, b string) int {
	na, errA := strconv.Atoi(a)
	nb, errB := strconv.Atoi(b)
	switch {
	case errA == nil && errB == nil:
		return cmp.Compare(na, nb)
	case errA == nil:
		return -1
	case errB == nil:
		return 1
	}
	return cmp.Compare(a, b)
}

// gatherRep is one Representation's segments, held and on disk, by number.
func (h *historyTrimmer) gatherRep(ref index.RepRef, rep *index.RepresentationState) trimRep {
	loc := store.RepLocation{DataDir: h.dataDir, ChannelID: h.id, PeriodID: ref.PeriodID,
		MediaType: ref.MediaType, ASID: ref.ASID, RepID: ref.RepID}
	tr := trimRep{ref: ref, dir: loc.Dir(), cut: cutRep{Kind: cutKindOf(ref.MediaType)}}
	type entry struct {
		seg  cutSeg
		trim trimSeg
	}
	var all []entry
	inIndex := make(map[uint64]bool)
	for _, s := range rep.Held() {
		inIndex[s.SegNo] = true
		c := cutSeg{SegNo: s.SegNo, InIndex: true}
		if s.Timescale > 0 {
			c.Timed, c.Start, c.End = true, s.StartSec(), s.EndSec()
		}
		path := s.Path
		if path == "" {
			path = loc.SegmentPath(s.SegNo, store.ExtFMP4)
		}
		all = append(all, entry{c, trimSeg{segNo: s.SegNo, path: path, inIndex: true}})
	}
	files, err := store.RepFiles(tr.dir)
	if err != nil {
		slog.Warn("history trim: representation directory unreadable", "id", h.id, "dir", tr.dir, "err", err)
	}
	for n, f := range files {
		if inIndex[n] {
			continue
		}
		all = append(all, entry{cutSeg{SegNo: n}, trimSeg{segNo: n, path: f.Path}})
	}
	slices.SortFunc(all, func(a, b entry) int { return cmp.Compare(a.seg.SegNo, b.seg.SegNo) })
	for _, e := range all {
		tr.cut.Segs = append(tr.cut.Segs, e.seg)
		tr.segs = append(tr.segs, e.trim)
	}
	return tr
}

func cutKindOf(mediaType string) cutKind {
	switch mediaType {
	case index.MediaVideo:
		return cutVideo
	case index.MediaAudio:
		return cutAudio
	case index.MediaText:
		return cutText
	}
	return cutOther
}

// newestFile is the modification time of tp's newest segment file: the
// reference Representation's highest held number, else any's. Zero when
// none can be read.
func (h *historyTrimmer) newestFile(ctx context.Context, tp *trimPeriod) (time.Time, error) {
	reps := make([]cutRep, len(tp.reps))
	for i, r := range tp.reps {
		reps[i] = r.cut
	}
	order := make([]int, 0, len(tp.reps))
	if ref := referenceRep(reps); ref >= 0 {
		order = append(order, ref)
	}
	for i := range tp.reps {
		order = append(order, i)
	}
	for _, i := range order {
		if err := ctx.Err(); err != nil {
			return time.Time{}, err
		}
		segs := tp.reps[i].segs
		for j := len(segs) - 1; j >= 0; j-- {
			if !segs[j].inIndex {
				continue
			}
			if info, err := h.lstat(segs[j].path); err == nil {
				return info.ModTime(), nil
			}
			break
		}
	}
	return time.Time{}, nil
}

// stat fills in each segment's size and modification time, or that its file
// is gone. A file that cannot be stat'ed for any other reason counts as just
// modified, which keeps it. Without the byte rule only the segments the age
// rule could cut, or could count as held back, are stat'ed: a plan with
// every file taken as old cuts and holds back at least as much as the real
// one, and the others keep a zero ModTime, which planCut reads as just
// modified. It checks ctx before each Representation.
func (h *historyTrimmer) stat(ctx context.Context, periods []*trimPeriod, in cutInput, all bool) error {
	reach := make([][]int, len(in.Periods))
	if !all {
		optimistic := cutInput{MaxAge: in.MaxAge, Floor: in.Floor, Now: in.Now,
			Periods: make([]cutPeriod, len(in.Periods))}
		old := time.Unix(1, 0)
		for p, per := range in.Periods {
			optimistic.Periods[p] = cutPeriod{Listed: per.Listed, Reps: make([]cutRep, len(per.Reps))}
			for x, rep := range per.Reps {
				segs := slices.Clone(rep.Segs)
				for i := range segs {
					segs[i].ModTime = old
				}
				optimistic.Periods[p].Reps[x] = cutRep{Kind: rep.Kind, Segs: segs}
			}
		}
		for p, pc := range planCut(optimistic).Periods {
			reach[p] = make([]int, len(pc.Delete))
			for x := range pc.Delete {
				reach[p][x] = max(pc.Delete[x], pc.reach[x])
			}
		}
	}
	for p, per := range in.Periods {
		for x, rep := range per.Reps {
			if err := ctx.Err(); err != nil {
				return err
			}
			n := len(rep.Segs)
			if !all {
				n = reach[p][x]
			}
			for i := range n {
				h.statSeg(&rep.Segs[i], periods[p].reps[x].segs[i].path)
			}
		}
	}
	return nil
}

func (h *historyTrimmer) statSeg(s *cutSeg, path string) {
	info, err := h.lstat(path)
	switch {
	case err == nil:
		s.Size, s.ModTime = info.Size(), info.ModTime()
	case errors.Is(err, fs.ErrNotExist):
		s.Gone = true
	default:
		s.ModTime = time.Time{}
	}
}

// stepItem is one segment a step may delete.
type stepItem struct {
	period, rep int
	seg         trimSeg
}

// apply deletes what plan says, oldest first, in steps of at most
// stepFiles segment files. A period planned whole loses its Representations'
// init, sidecar and temp files and its empty directories in the step that
// deletes its last segment.
func (h *historyTrimmer) apply(ctx context.Context, periods []*trimPeriod, plan cutPlan) (passResult, error) {
	var items []stepItem
	last := make(map[int]int) // period -> index of its last item
	for p, tp := range periods {
		pc := plan.Periods[p]
		longest := 0
		for _, n := range pc.Delete {
			longest = max(longest, n)
		}
		// Round robin over the period's Representations, so that a step
		// boundary leaves them about equally trimmed.
		for i := range longest {
			for x, n := range pc.Delete {
				if i < n {
					items = append(items, stepItem{period: p, rep: x, seg: tp.reps[x].segs[i]})
				}
			}
		}
		if pc.Whole {
			last[p] = len(items) - 1
		}
	}
	planned := make([]bool, len(periods))
	for p := range periods {
		planned[p] = plan.Periods[p].Whole
	}
	var res passResult
	for start := 0; start < len(items); start += h.stepFiles {
		end := min(start+h.stepFiles, len(items))
		var cleanup []int
		for p, at := range last {
			if at >= start && at < end {
				cleanup = append(cleanup, p)
			}
		}
		slices.Sort(cleanup)
		var stepRes passResult
		stopped := false
		err := h.exclusive(ctx, func() error {
			if h.mode() != ModeLive {
				stopped = true
				return nil
			}
			stepRes = h.step(periods, items[start:end], planned, cleanup)
			return nil
		})
		if stepRes.files > 0 || stepRes.periods > 0 {
			h.stepDone(stepRes)
		}
		res.files += stepRes.files
		res.bytes += stepRes.bytes
		res.periods += stepRes.periods
		if err != nil || stopped {
			return res, err
		}
	}
	return res, nil
}

// stepDone records a step that deleted something in the counters. The disk
// figure needs no walk: each file the step removed was reported lost.
func (h *historyTrimmer) stepDone(r passResult) {
	h.mu.Lock()
	h.trimmedFiles += r.files
	h.trimmedBytes += r.bytes
	h.lastTrimmed = h.now()
	h.mu.Unlock()
}

// step deletes items, one prefix per Representation, then cleans up the
// periods in cleanup, whose last items these are. whole says which periods
// the plan takes whole; one the origin lists again by now is not. It runs on
// the processor's goroutine.
//
// Each prefix is clipped to what the index still holds now: it stops below a
// held number the plan did not name (one stored since), and, unless its
// period goes whole, below the Representation's newest held number, so the
// Representation keeps a segment to resume from. The index lets a number go
// before its file goes (TrimRep); a file the index never held goes only when
// a held number above it went too, so the numbers let go cover it.
func (h *historyTrimmer) step(periods []*trimPeriod, items []stepItem, whole []bool, cleanup []int) passResult {
	type key struct{ period, rep int }
	var order []key
	byRep := make(map[key][]trimSeg)
	for _, it := range items {
		k := key{it.period, it.rep}
		if _, ok := byRep[k]; !ok {
			order = append(order, k)
		}
		byRep[k] = append(byRep[k], it.seg)
	}
	listing := h.listing()
	goesWhole := func(p int) bool { return whole[p] && !listing.has(periods[p].id) }
	var res passResult
	count := func(size int64) {
		res.files++
		res.bytes += size
		if h.lost != nil {
			h.lost(size)
		}
	}
	for _, k := range order {
		tr := periods[k.period].reps[k.rep]
		paths := h.clipAndTrim(tr, byRep[k], goesWhole(k.period))
		h.removeFiles(paths, count)
	}
	if h.trimmed != nil && len(order) > 0 {
		h.trimmed(h.ci.RetainedSince)
	}
	for _, p := range cleanup {
		if goesWhole(p) && h.removePeriod(periods[p]) {
			res.periods++
		}
	}
	return res
}

// clipAndTrim trims tr's index through the clipped prefix of segs and
// returns the files to delete.
func (h *historyTrimmer) clipAndTrim(tr trimRep, segs []trimSeg, whole bool) []string {
	rep := h.ci.FindRep(tr.ref.PeriodID, tr.ref.ASID, tr.ref.RepID)
	if rep == nil {
		return nil
	}
	heldNow := rep.Held()
	held := make(map[uint64]bool, len(heldNow))
	var newest uint64
	for _, s := range heldNow {
		held[s.SegNo] = true
		newest = max(newest, s.SegNo)
	}
	planned := make(map[uint64]bool, len(segs))
	for _, s := range segs {
		planned[s.segNo] = true
	}
	limit := uint64(math.MaxUint64)
	if !whole {
		if len(heldNow) == 0 {
			return nil
		}
		limit = newest
	}
	for _, s := range heldNow {
		if !planned[s.SegNo] && s.SegNo < limit && s.SegNo < segs[len(segs)-1].segNo {
			limit = s.SegNo
		}
	}
	var through uint64
	found := false
	for _, s := range segs {
		if s.segNo < limit {
			through, found = s.segNo, true
		}
	}
	if !found {
		return nil
	}
	var lastHeld uint64
	anyHeld := false
	for _, s := range heldNow {
		if s.SegNo <= through {
			lastHeld, anyHeld = max(lastHeld, s.SegNo), true
		}
	}
	paths := h.ci.TrimRep(tr.ref, through)
	for _, s := range segs {
		if s.inIndex || held[s.segNo] || s.segNo > through {
			continue
		}
		if whole || (anyHeld && s.segNo < lastHeld) {
			paths = append(paths, s.path)
		}
	}
	return paths
}

// removePeriod removes what is left of a period that went whole: each of its
// Representations' init, sidecar and temp files, then each directory that is
// empty, so a file that must stay (origin.mpd, decrypt.json) keeps its own.
// A Representation with a segment file still on disk keeps everything. It
// reports whether every Representation of the period was removed.
func (h *historyTrimmer) removePeriod(tp *trimPeriod) bool {
	asDirs := make(map[string]bool)
	removed := true
	for _, tr := range tp.reps {
		asDirs[filepath.Dir(tr.dir)] = true
		if rep := h.ci.FindRep(tr.ref.PeriodID, tr.ref.ASID, tr.ref.RepID); rep != nil && len(rep.Held()) > 0 {
			removed = false
			continue
		}
		if files, err := store.RepFiles(tr.dir); err != nil || len(files) > 0 {
			removed = false
			continue
		}
		store.RemoveFiles([]string{
			filepath.Join(tr.dir, store.InitFileName),
			filepath.Join(tr.dir, store.SidecarFileName),
		}, h.lost)
		h.removeTempFiles(tr.dir)
		removeIfEmpty(tr.dir)
	}
	periodDir := ""
	for dir := range asDirs {
		removeIfEmpty(dir)
		periodDir = filepath.Dir(dir)
	}
	if periodDir != "" {
		removeIfEmpty(periodDir)
	}
	return removed
}

// removeTempFiles removes the temp files (store.TempPrefix) of a killed or
// abandoned write in dir, reporting each one lost: a walk may have counted
// it. One never reported gained only makes the figure smaller, which keeps
// more.
func (h *historyTrimmer) removeTempFiles(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var paths []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), store.TempPrefix) && e.Type().IsRegular() {
			paths = append(paths, filepath.Join(dir, e.Name()))
		}
	}
	store.RemoveFiles(paths, h.lost)
}

// removeIfEmpty removes dir if it is an empty directory. It never removes
// anything inside it.
func removeIfEmpty(dir string) {
	_ = os.Remove(dir)
}

// historyCounters is what a trimmer has done since its runtime started.
type historyCounters struct {
	files, bytes int64
	last         time.Time
	overLimit    bool
}

func (h *historyTrimmer) counters() historyCounters {
	h.mu.Lock()
	defer h.mu.Unlock()
	return historyCounters{files: h.trimmedFiles, bytes: h.trimmedBytes, last: h.lastTrimmed, overLimit: h.overLimit}
}
