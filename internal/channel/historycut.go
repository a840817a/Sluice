package channel

import (
	"math"
	"slices"
	"sort"
	"time"
)

// cutKind is what a Representation carries, as far as the cut rule cares:
// only video and audio can be a period's reference.
type cutKind int

const (
	cutOther cutKind = iota
	cutVideo
	cutAudio
	cutText
)

// cutSeg is one stored segment of a Representation.
type cutSeg struct {
	SegNo uint64
	// Timed is whether Start and End are known (the index has a Timescale).
	// An untimed segment is a file the index lacks.
	Timed      bool
	Start, End float64 // seconds, on the Representation's own clock
	InIndex    bool
	Size       int64
	ModTime    time.Time
	// Gone is whether the file is already missing: it frees nothing and no
	// mtime guards it.
	Gone bool
}

// cutRep is one Representation's segments, oldest number first.
type cutRep struct {
	Kind cutKind
	Segs []cutSeg
}

// cutPeriod is one period. Listed is whether the origin (or a variant)
// still lists it; unlisted periods precede every listed one.
type cutPeriod struct {
	Listed bool
	Reps   []cutRep
}

// cutInput is everything planCut reads. Periods are oldest first.
type cutInput struct {
	Periods []cutPeriod
	// MaxAge is the operator's age limit; 0 = no age rule.
	MaxAge time.Duration
	// Excess is how many bytes the history is over the operator's byte
	// limit; 0 = no byte rule.
	Excess int64
	// Floor is the live window's span: a Representation's newest Floor of
	// media is never cut.
	Floor time.Duration
	Now   time.Time
}

// periodCut is the plan for one period: Delete[x] is how many of rep x's
// oldest segments go (Segs[:Delete[x]]); Whole is whether the period goes
// with its init, sidecar and directories.
//
// HeldBack[x] is how many timed segments of rep x beyond Delete[x] only the
// time condition (End <= T) keeps: aged, floored, modified at least
// max(MaxAge, Floor) ago, and not a listed period's kept newest. A rep
// whose timestamps run ahead of the reference's has some; under the age
// rule they would otherwise go. reach[x] is the end of that run, segments
// of every kind, for the trimmer's stat.
type periodCut struct {
	Whole    bool
	Delete   []int
	HeldBack []int
	reach    []int
}

// cutPlan is planCut's answer, one periodCut per input period.
// OverLimit is whether the byte rule could not free Excess.
type cutPlan struct {
	Periods   []periodCut
	OverLimit bool
}

// planCut decides which oldest segments of a limited history go. It reads
// nothing but its input: no files, no clock, no package state.
//
// Terms, for rep x of period p and its segment at index i:
//
//	dur(x,i)    End-Start of a timed segment when it lies in [0, 4 x the
//	            lower median of x's positive timed durations], else 0; 0 if
//	            untimed
//	back(x,i)   summed dur of x's segments after i; holes, untimed
//	            segments, rewinds and jumps past the cap add nothing (a
//	            rebuilt fMP4 segment ends where the next starts)
//	reference   p's first video rep, else first audio; never text. None,
//	            or one with no segments: p has no reference
//	D(p)        the reference's summed dur, 0 without one
//	carry(p)    sum of D over newer periods; gaps between periods count 0
//	aged        MaxAge > 0 and carry(p)+back(x,i) >= MaxAge
//	floored     carry(p)+back(x,i) >= Floor
//	T(p)        +Inf if every reference segment is aged (no reference:
//	            if carry(p) >= MaxAge); else the largest End of an aged
//	            timed reference segment; -Inf if none. On monotone times that
//	            is the newest aged one's; a rewind or a bogus End inside the
//	            aged run raises it, so it never holds the reference back
//	prefix(x, ok, T)
//	            the longest run from x's oldest segment in which every
//	            segment is ok and is timed with End <= T, or untimed with a
//	            timed segment after it in the run, or untimed with T = +Inf
//	E(x,i)      the largest End of x's timed segments up to i: the byte
//	            rule's End, so that a rewind or a bogus End never stops a
//	            run, as T(p) never stops the age rule's reference
//	depth(x,i)  carry(p)+back(x,i): how much newer media rep x holds
//
// Per rep x of period p:
//
//  1. nAge = prefix(x, aged, T(p)).
//  2. nByte, only if Excess > 0: positions run oldest period first, one
//     "whole period" for a period with no reference, else one per timed
//     reference segment i at Tb = E(ref,i) and depth b = depth(ref,i). At
//     a position older periods' reps cut prefix(floored, +Inf) and its own
//     reps the longest run of floored segments with depth >= b, timed with
//     E <= Tb or untimed with such a segment after them: no rep is cut
//     deeper, in its own summed media time, than the reference. The first position whose
//     freed Size (Gone frees nothing) reaches Excess wins; none does: the
//     last position, and OverLimit.
//  3. n = min(max(nAge, nByte), prefix(x, floored, +Inf)).
//  4. n stops at the first segment, not Gone, modified less than Floor ago
//     (inside nByte) or max(MaxAge, Floor) ago (otherwise); a zero ModTime
//     is just modified.
//  5. A listed period keeps its newest segment in each rep. An unlisted
//     period is Whole iff it has a rep and every rep has n = len.
//
// With MaxAge and Excess both 0 nothing goes. Only max(nAge, nByte), the
// operator's two limits, ever raises a prefix; every other term lowers it.
// An input that defeats the shared time (rewind, jump, lagging rep, other
// epoch, hole, untimed file) fails End <= T early or adds nothing to back,
// so it keeps more; only a gap under the cap inside a rebuilt run, which
// looks like media, adds to back.
func planCut(in cutInput) cutPlan {
	plan := cutPlan{Periods: make([]periodCut, len(in.Periods))}
	for p, per := range in.Periods {
		plan.Periods[p].Delete = make([]int, len(per.Reps))
		plan.Periods[p].HeldBack = make([]int, len(per.Reps))
		plan.Periods[p].reach = make([]int, len(per.Reps))
	}
	if in.MaxAge <= 0 && in.Excess <= 0 {
		return plan
	}
	c := newCutter(in)

	var nByte [][]int
	if in.Excess > 0 {
		nByte, plan.OverLimit = c.byteCut()
	}
	ageGuard := max(in.MaxAge, in.Floor)
	for p, per := range in.Periods {
		t := c.cutTime(p)
		whole := len(per.Reps) > 0
		for x, rep := range per.Reps {
			aged := func(i int) bool { return c.aged(p, x, i) }
			n := cutPrefix(rep.Segs, aged, t)
			byteN := 0
			if nByte != nil {
				byteN = nByte[p][x]
				n = max(n, byteN)
			}
			n = min(n, c.full[p][x])
			for i := range n {
				guard := ageGuard
				if i < byteN {
					guard = in.Floor
				}
				if s := rep.Segs[i]; !s.Gone && (s.ModTime.IsZero() || in.Now.Sub(s.ModTime) < guard) {
					n = i
					break
				}
			}
			if per.Listed && len(rep.Segs) > 0 {
				n = min(n, len(rep.Segs)-1)
			}
			if n < len(rep.Segs) {
				whole = false
			}
			plan.Periods[p].Delete[x] = n
			if in.MaxAge > 0 {
				old := func(i int) bool {
					s := rep.Segs[i]
					return c.aged(p, x, i) && c.floored(p, x, i) &&
						(s.Gone || !s.ModTime.IsZero() && in.Now.Sub(s.ModTime) >= ageGuard)
				}
				reach := cutPrefix(rep.Segs, old, math.Inf(1))
				if per.Listed && len(rep.Segs) > 0 {
					reach = min(reach, len(rep.Segs)-1)
				}
				plan.Periods[p].reach[x] = reach
				for i := n; i < reach; i++ {
					if rep.Segs[i].Timed {
						plan.Periods[p].HeldBack[x]++
					}
				}
			}
		}
		plan.Periods[p].Whole = whole && !per.Listed
	}
	return plan
}

// cutter holds what planCut derives from its input once.
type cutter struct {
	in            cutInput
	maxAge, floor float64
	refs          []int         // per period: the reference rep, -1 for none
	carry         []float64     // per period
	back          [][][]float64 // per period, rep, segment
	full          [][]int       // per period, rep: prefix(floored, +Inf)
}

func newCutter(in cutInput) *cutter {
	c := &cutter{
		in:     in,
		maxAge: in.MaxAge.Seconds(),
		floor:  in.Floor.Seconds(),
		refs:   make([]int, len(in.Periods)),
		carry:  make([]float64, len(in.Periods)),
		back:   make([][][]float64, len(in.Periods)),
		full:   make([][]int, len(in.Periods)),
	}
	var newer float64
	for p := len(in.Periods) - 1; p >= 0; p-- {
		per := in.Periods[p]
		c.carry[p] = newer
		c.refs[p] = referenceRep(per.Reps)
		c.back[p] = make([][]float64, len(per.Reps))
		for x, rep := range per.Reps {
			b := make([]float64, len(rep.Segs))
			dur := segDurations(rep.Segs)
			var sum float64
			for i := len(rep.Segs) - 1; i >= 0; i-- {
				b[i] = sum
				sum += dur[i]
			}
			c.back[p][x] = b
			if x == c.refs[p] {
				newer += sum
			}
		}
	}
	for p, per := range in.Periods {
		c.full[p] = make([]int, len(per.Reps))
		for x, rep := range per.Reps {
			floored := func(i int) bool { return c.floored(p, x, i) }
			c.full[p][x] = cutPrefix(rep.Segs, floored, math.Inf(1))
		}
	}
	return c
}

// segDurCapMedians is how many typical segment durations a segment's
// duration may be and still be believed.
const segDurCapMedians = 4

// segDurations is how much media each of segs counts for: a timed
// segment's End-Start when it lies in [0, cap], else 0; an untimed one 0.
// cap is segDurCapMedians times the lower median of the rep's positive timed
// durations. A rebuilt fMP4 segment ends where the next one starts, so a
// jump of the clock between them is one huge duration and a rewind a
// negative one, and an origin can declare a duration its media lacks: a
// duration outside the believable range is not believed at all. Counting it
// as 0 rather than as the cap adds no media that is not there; the
// segment's real media is then not counted either, which keeps more. A
// duration inside the range is believed whatever the file holds.
func segDurations(segs []cutSeg) []float64 {
	dur := make([]float64, len(segs))
	var positive []float64
	for i, s := range segs {
		if s.Timed {
			dur[i] = s.End - s.Start
			if dur[i] > 0 {
				positive = append(positive, dur[i])
			}
		}
	}
	// Lower median: robust while under half the durations are bogus, and
	// the shorter of two; 4x believes 2-12 s HLS segments once the median is
	// 3 s or more. Below that the longer ones count 0 (keeps more), but at
	// least half the positive durations are at most the median and count.
	var limit float64
	if len(positive) > 0 {
		slices.Sort(positive)
		limit = segDurCapMedians * positive[(len(positive)-1)/2]
	}
	for i := range dur {
		if dur[i] < 0 || dur[i] > limit {
			dur[i] = 0
		}
	}
	return dur
}

// referenceRep is the index of the first video rep, else of the first audio
// rep, else -1. A reference with no segments has no time to give and counts
// as none: that keeps more than the vacuous "every segment is aged".
func referenceRep(reps []cutRep) int {
	for _, kind := range []cutKind{cutVideo, cutAudio} {
		for x, rep := range reps {
			if rep.Kind != kind {
				continue
			}
			if len(rep.Segs) == 0 {
				return -1
			}
			return x
		}
	}
	return -1
}

func (c *cutter) aged(p, x, i int) bool {
	return c.maxAge > 0 && c.carry[p]+c.back[p][x][i] >= c.maxAge
}

func (c *cutter) floored(p, x, i int) bool {
	return c.carry[p]+c.back[p][x][i] >= c.floor
}

// cutTime is T(p).
func (c *cutter) cutTime(p int) float64 {
	ref := c.refs[p]
	if ref < 0 {
		if c.maxAge > 0 && c.carry[p] >= c.maxAge {
			return math.Inf(1)
		}
		return math.Inf(-1)
	}
	t, every := math.Inf(-1), true
	for i, s := range c.in.Periods[p].Reps[ref].Segs {
		if !c.aged(p, ref, i) {
			every = false
		} else if s.Timed {
			t = max(t, s.End)
		}
	}
	if every {
		return math.Inf(1)
	}
	return t
}

// cutPrefix is prefix(segs, ok, t): the longest run from the oldest
// segment in which every segment is ok and is timed with End <= t, or
// untimed with a timed segment after it in the run, or untimed with
// t = +Inf.
func cutPrefix(segs []cutSeg, ok func(i int) bool, t float64) int {
	n := 0
	for i, s := range segs {
		if !ok(i) {
			break
		}
		if !s.Timed {
			if math.IsInf(t, 1) {
				n = i + 1
			}
			continue
		}
		if !(s.End <= t) {
			break
		}
		n = i + 1
	}
	return n
}

// freedBytes is what deleting segs[:n] frees.
func freedBytes(segs []cutSeg, n int) int64 {
	var sum int64
	for _, s := range segs[:n] {
		if !s.Gone {
			sum += s.Size
		}
	}
	return sum
}

// timedRun is one rep's byte-rule run within its own period: the timed
// segments of the run prefix(floored, +Inf). Their E never falls, and the
// smallest depth (carry + back) met so far never rises, so the cut at a
// position (Tb, b) is two binary searches.
type timedRun struct {
	ends     []float64 // E of each timed segment in the run
	minDepth []float64 // the smallest depth of any segment up to it
	n        []int     // the prefix length that ends with it
	freed    []int64   // the bytes that prefix frees
}

func newTimedRun(segs []cutSeg, ok func(i int) bool, depth func(i int) float64) timedRun {
	var r timedRun
	limit := cutPrefix(segs, ok, math.Inf(1))
	var freed int64
	least, latest := math.Inf(1), math.Inf(-1)
	for i, s := range segs[:limit] {
		if !s.Gone {
			freed += s.Size
		}
		least = min(least, depth(i))
		if s.Timed {
			latest = max(latest, s.End)
			r.ends = append(r.ends, latest)
			r.minDepth = append(r.minDepth, least)
			r.n = append(r.n, i+1)
			r.freed = append(r.freed, freed)
		}
	}
	return r
}

// at is the cut at a position whose reference segment ends at tb with
// depth b: the longest run whose segments are floored, have a depth of at
// least b, and are timed with E <= tb (or untimed with such a segment after
// them); and the bytes it frees.
func (r timedRun) at(tb, b float64) (int, int64) {
	k := sort.Search(len(r.ends), func(j int) bool { return r.ends[j] > tb })
	k = min(k, sort.Search(len(r.minDepth), func(j int) bool { return r.minDepth[j] < b }))
	if k == 0 {
		return 0, 0
	}
	return r.n[k-1], r.freed[k-1]
}

// byteCut is step 2: each rep's nByte, and whether no position freed Excess.
func (c *cutter) byteCut() ([][]int, bool) {
	type position struct {
		p     int
		tb, b float64 // the reference segment's E and depth
	}
	var (
		last, win *position
		older     int64 // freed by every period before p, each cut at full
		runs      = make([][]timedRun, len(c.in.Periods))
		fullFree  = make([]int64, len(c.in.Periods))
	)
	for p, per := range c.in.Periods {
		for x, rep := range per.Reps {
			fullFree[p] += freedBytes(rep.Segs, c.full[p][x])
		}
	}
search:
	for p, per := range c.in.Periods {
		ref := c.refs[p]
		if ref < 0 {
			last = &position{p, math.Inf(1), 0}
			if older+fullFree[p] >= c.in.Excess {
				win = last
				break search
			}
			older += fullFree[p]
			continue
		}
		runs[p] = make([]timedRun, len(per.Reps))
		for x, rep := range per.Reps {
			floored := func(i int) bool { return c.floored(p, x, i) }
			depth := func(i int) float64 { return c.carry[p] + c.back[p][x][i] }
			runs[p][x] = newTimedRun(rep.Segs, floored, depth)
		}
		latest := math.Inf(-1)
		for i, s := range per.Reps[ref].Segs {
			if !s.Timed {
				continue
			}
			latest = max(latest, s.End)
			last = &position{p, latest, c.carry[p] + c.back[p][ref][i]}
			freed := older
			for x := range per.Reps {
				_, f := runs[p][x].at(last.tb, last.b)
				freed += f
			}
			if freed >= c.in.Excess {
				win = last
				break search
			}
		}
		older += fullFree[p]
	}
	over := win == nil
	if over {
		win = last
	}
	nByte := make([][]int, len(c.in.Periods))
	for p, per := range c.in.Periods {
		nByte[p] = make([]int, len(per.Reps))
		if win == nil || p > win.p {
			continue
		}
		for x := range per.Reps {
			if p < win.p || math.IsInf(win.tb, 1) {
				nByte[p][x] = c.full[p][x]
			} else {
				nByte[p][x], _ = runs[p][x].at(win.tb, win.b)
			}
		}
	}
	return nByte, over
}
