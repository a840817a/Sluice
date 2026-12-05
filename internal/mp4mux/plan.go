package mp4mux

import (
	"context"
	"fmt"
	"math"
	"math/big"
	"slices"
)

type run struct{ n, v uint32 }

type cttsRun struct {
	n uint32
	v int32
}

// chunk is a run of samples of one segment that the output stores together.
type chunk struct {
	seg   int32  // segment index in the track
	inSeg uint32 // first sample's index in the fragment
	first uint32 // first sample's index in the track
	count uint32
	desc  uint32
	start int64  // output decode time of the first sample
	size  uint64 // bytes
	off   uint64 // offset inside the mdat payload
}

// trackPlan is everything pass 1 learns about one track, as columns.
type trackPlan struct {
	tr      Track
	spec    TrackSpec
	entries uint32 // sample entries in spec.Stsd
	refs    []SegmentRef
	cur     *TrackSpec
	pos     int
	outTs   uint32

	stsz     []uint32
	stts     []run
	ctts     []cttsRun
	stss     []uint32
	nonSync  bool
	chunks   []chunk
	nSamples uint32
	minCTS   int64
	maxCTS   int64

	started bool
	t0      *big.Rat // presentation time of the first sample, seconds
	k       *big.Rat // global decode time of the first sample, seconds
	c0      int64    // CTS of the first sample

	// Stretch state.
	sF, dFirst   int64 // source decode time and output position of the stretch's first sample
	srcNext      int64 // source decode time after the last sample
	srcLastStart int64
	lastStart    int64 // output decode time of the last sample
	end          int64 // output decode time after the last sample
	overflow     bool

	open  bool
	ck    chunk
	ckDur int64

	// Filled by finish.
	shift      int64
	mediaTime  int64
	delayMovie int64
	delayTicks int64
	presMovie  int64 // delay plus media duration, movie ticks
	stsc       []stscRun
}

type stscRun struct{ first, per, desc uint32 }

type peeked struct {
	frag Fragment
	pos  int
	p    *big.Rat // first sample's presentation time in the source clock
	ok   bool
}

// Plan indexes every track (pass 1). All errors that can be known from the
// sample tables surface here, before a byte is written. The returned Layout
// keeps only columns (about 12 bytes per video sample), not the fragments.
func Plan(ctx context.Context, tracks []Track) (*Layout, error) {
	if len(tracks) == 0 {
		return nil, internalErr("no tracks")
	}
	plans := make([]*trackPlan, len(tracks))
	var stretches []int
	for i, tr := range tracks {
		spec := tr.Spec()
		if spec.Timescale == 0 {
			return nil, internalErr("track %d has timescale 0", i)
		}
		ents, err := stsdEntries(spec.Stsd)
		if err != nil {
			return nil, fmt.Errorf("mp4mux: track %d: %w", i, err)
		}
		p := &trackPlan{tr: tr, spec: spec, entries: uint32(len(ents)), refs: tr.Segments(), outTs: spec.Timescale,
			minCTS: math.MaxInt64, maxCTS: math.MinInt64}
		p.cur = &p.spec
		for j, r := range p.refs {
			if j > 0 && r.Stretch < p.refs[j-1].Stretch {
				return nil, internalErr("track %d: stretch %d follows %d", i, r.Stretch, p.refs[j-1].Stretch)
			}
			if r.Spec != nil && r.Spec.Timescale == 0 {
				return nil, internalErr("track %d segment %d: timescale 0", i, j)
			}
			if len(stretches) == 0 || !slices.Contains(stretches, r.Stretch) {
				stretches = append(stretches, r.Stretch)
			}
		}
		plans[i] = p
	}
	slices.Sort(stretches)

	origin := new(big.Rat) // O: where the current stretch starts
	for _, j := range stretches {
		peeks := make([]peeked, len(plans))
		var anchor *big.Rat
		for i, p := range plans {
			pk, err := p.peek(ctx, j)
			if err != nil {
				return nil, fmt.Errorf("track %d: %w", i, err)
			}
			peeks[i] = pk
			if pk.ok && (anchor == nil || pk.p.Cmp(anchor) < 0) {
				anchor = pk.p
			}
		}
		if anchor == nil {
			continue
		}
		next := new(big.Rat).Set(origin)
		for i, p := range plans {
			if !peeks[i].ok {
				continue
			}
			end, err := p.process(ctx, j, peeks[i], anchor, origin)
			if err != nil {
				return nil, fmt.Errorf("track %d: %w", i, err)
			}
			if end.Cmp(next) > 0 {
				next = end
			}
		}
		origin = next
	}
	for i, p := range plans {
		if p.nSamples == 0 {
			return nil, malformed("track %d has no samples", i)
		}
		if err := p.finish(); err != nil {
			return nil, fmt.Errorf("track %d: %w", i, err)
		}
	}
	return newLayout(plans)
}

// useSpec switches to the spec of segment pos when it starts a new init.
func (p *trackPlan) useSpec(pos int) error {
	cur, err := nextSpec(&p.spec, p.cur, p.refs, pos)
	if err != nil {
		return err
	}
	p.cur = cur
	return nil
}

// nextSpec returns the spec in force from segment pos of refs on, given
// first, the track's spec, and cur, the one in force before pos. A new init
// must be compatible with first, and inside a stretch, which is when an
// earlier segment of the same stretch exists, it may not change the
// timescale or the edit list either: the stretch's samples share one clock.
func nextSpec(first, cur *TrackSpec, refs []SegmentRef, pos int) (*TrackSpec, error) {
	ref := refs[pos]
	if ref.Spec == nil || ref.Spec == cur {
		return cur, nil
	}
	if err := compatible(first, ref.Spec); err != nil {
		return nil, err
	}
	inside := pos > 0 && refs[pos-1].Stretch == ref.Stretch
	if inside && (ref.Spec.Timescale != cur.Timescale || ref.Spec.MediaTime != cur.MediaTime) {
		return nil, newError(CodeCodecParamsDiffer, "timescale or edit list changes inside a stretch")
	}
	return ref.Spec, nil
}

// peek reads segments of stretch j up to the first one that has samples and
// leaves p.pos on it.
func (p *trackPlan) peek(ctx context.Context, j int) (peeked, error) {
	for p.pos < len(p.refs) && p.refs[p.pos].Stretch < j {
		p.pos++
	}
	for ; p.pos < len(p.refs) && p.refs[p.pos].Stretch == j; p.pos++ {
		if err := ctx.Err(); err != nil {
			return peeked{}, err
		}
		if err := p.useSpec(p.pos); err != nil {
			return peeked{}, fmt.Errorf("segment %d: %w", p.pos, err)
		}
		f, err := p.tr.Read(ctx, p.pos, false)
		if err != nil {
			return peeked{}, fmt.Errorf("segment %d: %w", p.pos, err)
		}
		if len(f.Samples) == 0 {
			continue
		}
		pts := frac(f.BaseDTS+f.Samples[0].CTS-p.cur.MediaTime, p.cur.Timescale)
		return peeked{frag: f, pos: p.pos, p: pts, ok: true}, nil
	}
	return peeked{}, nil
}

// process adds stretch j of this track and returns where the stretch ends
// on the shared clock.
func (p *trackPlan) process(ctx context.Context, j int, pk peeked, anchor, origin *big.Rat) (*big.Rat, error) {
	f := pk.frag
	srcTs := p.cur.Timescale
	c0 := f.Samples[0].CTS
	pres := new(big.Rat).Sub(new(big.Rat).Add(origin, pk.p), anchor) // presentation start on the shared clock
	g := new(big.Rat).Sub(pres, frac(c0, srcTs))                     // decode start
	p.dFirst = 0
	if !p.started {
		p.started = true
		p.t0 = pres
		p.k = g
		p.c0 = p.convCTS(c0)
	} else {
		d, ok := roundScaled(new(big.Rat).Sub(g, p.k), int64(p.outTs))
		if !ok {
			return nil, malformed("stretch %d: time out of range", j)
		}
		p.dFirst = d
		if err := p.setLastDelta(d - p.lastStart); err != nil {
			return nil, fmt.Errorf("stretch %d starts before the previous one ends: %w", j, err)
		}
	}
	p.sF = f.BaseDTS
	first := true
	pos := pk.pos
	for ; pos < len(p.refs) && p.refs[pos].Stretch == j; pos++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		fr := f
		if pos != pk.pos {
			if err := p.useSpec(pos); err != nil {
				return nil, fmt.Errorf("segment %d: %w", pos, err)
			}
			var err error
			if fr, err = p.tr.Read(ctx, pos, false); err != nil {
				return nil, fmt.Errorf("segment %d: %w", pos, err)
			}
		}
		if len(fr.Samples) == 0 {
			continue
		}
		if err := p.addFragment(fr, pos, first); err != nil {
			return nil, fmt.Errorf("segment %d: %w", pos, err)
		}
		first = false
	}
	p.pos = pos
	// End of the stretch on the shared clock: presentation start plus the
	// source span, holes included.
	end := new(big.Rat).Add(pres, frac(p.srcNext-p.sF, srcTs))
	return end, nil
}

func (p *trackPlan) convCTS(c int64) int64 {
	if p.cur.Timescale == p.outTs {
		return c
	}
	v, ok := mulDiv(c, uint64(p.outTs), uint64(p.cur.Timescale))
	if !ok {
		p.overflow = true
	}
	return v
}

// outPos maps a source decode time of the current stretch to the output
// timeline. Rescaling the offset from the stretch's first sample and
// rounding each position, not each duration, carries the rounding error
// instead of accumulating it.
func (p *trackPlan) outPos(s int64) int64 {
	rel := s - p.sF
	if p.cur.Timescale == p.outTs {
		return p.dFirst + rel
	}
	v, ok := mulDiv(rel, uint64(p.outTs), uint64(p.cur.Timescale))
	if !ok {
		p.overflow = true
	}
	return p.dFirst + v
}

// setLastDelta changes the last sample's duration so that it ends where the
// next sample starts: a hole lengthens it, a one-sample overlap shortens it.
func (p *trackPlan) setLastDelta(v int64) error {
	if v < 0 {
		return newError(CodeTimelineRegression, "next sample starts %d ticks before the previous sample's start", -v)
	}
	if v > math.MaxUint32 {
		return malformed("gap of %d ticks", v)
	}
	r := &p.stts[len(p.stts)-1]
	if r.n > 1 {
		r.n--
		p.stts = append(p.stts, run{1, uint32(v)})
	} else {
		r.v = uint32(v)
	}
	p.end = p.lastStart + v
	return nil
}

func (p *trackPlan) addFragment(f Fragment, seg int, first bool) error {
	p.closeChunk()
	if !first && f.BaseDTS != p.srcNext {
		if f.BaseDTS < p.srcLastStart {
			return newError(CodeTimelineRegression, "fragment starts at %d, before the previous sample's start %d", f.BaseDTS, p.srcLastStart)
		}
		pos := p.outPos(f.BaseDTS)
		if p.overflow {
			return malformed("time out of range")
		}
		if err := p.setLastDelta(pos - p.lastStart); err != nil {
			return err
		}
	}
	s := f.BaseDTS
	for i, smp := range f.Samples {
		start := p.outPos(s)
		end := p.outPos(s + int64(smp.Dur))
		cts := p.convCTS(smp.CTS)
		if p.overflow {
			return malformed("time out of range")
		}
		delta := end - start
		if delta < 0 || delta > math.MaxUint32 {
			return malformed("sample duration %d ticks out of range", delta)
		}
		if cts < math.MinInt32 || cts > math.MaxInt32 {
			return malformed("composition offset %d out of range", cts)
		}
		desc := smp.Desc
		if desc == 0 {
			desc = 1
		}
		if desc > p.entries {
			return malformed("sample description index %d, stsd has %d entries", desc, p.entries)
		}
		if p.open && (desc != p.ck.desc || p.ck.count > 0 && p.ckDur+delta > int64(p.outTs)) {
			p.closeChunk()
		}
		if !p.open {
			p.open = true
			p.ck = chunk{seg: int32(seg), inSeg: uint32(i), first: p.nSamples, desc: desc, start: start}
			p.ckDur = 0
		}
		p.ck.count++
		p.ck.size += uint64(smp.Size)
		p.ckDur += delta

		p.appendSample(smp, uint32(delta), cts)
		p.lastStart, p.end, p.srcLastStart = start, end, s
		s += int64(smp.Dur)
	}
	p.srcNext = s
	p.closeChunk()
	return nil
}

func (p *trackPlan) closeChunk() {
	if p.open {
		p.chunks = append(p.chunks, p.ck)
		p.open = false
	}
}

func (p *trackPlan) appendSample(s Sample, delta uint32, cts int64) {
	p.stsz = append(p.stsz, s.Size)
	if n := len(p.stts); n > 0 && p.stts[n-1].v == delta {
		p.stts[n-1].n++
	} else {
		p.stts = append(p.stts, run{1, delta})
	}
	if n := len(p.ctts); n > 0 && int64(p.ctts[n-1].v) == cts {
		p.ctts[n-1].n++
	} else {
		p.ctts = append(p.ctts, cttsRun{1, int32(cts)})
	}
	p.nSamples++
	if s.Sync {
		p.stss = append(p.stss, p.nSamples)
	} else {
		p.nonSync = true
	}
	p.minCTS = min(p.minCTS, cts)
	p.maxCTS = max(p.maxCTS, cts)
}

// finish derives what depends on the whole track: the CTS shift, the edit
// list and the stsc runs.
func (p *trackPlan) finish() error {
	p.closeChunk()
	if p.minCTS < 0 {
		p.shift = -p.minCTS
	}
	if p.maxCTS+p.shift > math.MaxUint32 {
		return malformed("composition offsets span %d ticks", p.maxCTS+p.shift)
	}
	p.mediaTime = p.c0 + p.shift
	d, ok1 := roundScaled(p.t0, 1000)
	dt, ok2 := roundScaled(p.t0, int64(p.outTs))
	total := new(big.Rat).Add(p.t0, frac(p.end, p.outTs))
	pm, ok3 := roundScaled(total, 1000)
	if !ok1 || !ok2 || !ok3 {
		return malformed("time out of range")
	}
	p.delayMovie, p.delayTicks, p.presMovie = d, dt, pm
	for i, c := range p.chunks {
		if n := len(p.stsc); n > 0 && p.stsc[n-1].per == c.count && p.stsc[n-1].desc == c.desc {
			continue
		}
		p.stsc = append(p.stsc, stscRun{first: uint32(i) + 1, per: c.count, desc: c.desc})
	}
	return nil
}
