package dashdecrypt

// What a DASH channel in key mode decrypt serves of the origin MPD: the
// manifest without ContentProtection for the AdaptationSets it decrypted.

import (
	"slices"

	imdp "github.com/a840817a/sluice/internal/mpd"
)

// servedView caches Serve for one parsed MPD and registry generation.
type servedView struct {
	src        *imdp.ParsedMPD
	generation uint64
	out        *imdp.ParsedMPD
}

// Serve returns p as the channel serves it: with ContentProtections, RawCPs
// and ParsedContentProtections cleared on every AdaptationSet the registry
// decrypted and on its Representations, and without the representations of
// those it refused: their init was never stored, so a player switching to
// one would find nothing. An AdaptationSet left with no representation is
// left out. It copies only the MPD, the periods, the AdaptationSets and the
// Representations it changes, and returns p
// itself when it changes none; p is never modified. The result is cached
// until p or the registry's generation changes.
func (r *Registry) Serve(p *imdp.ParsedMPD) *imdp.ParsedMPD {
	gen := r.generation.Load()
	if v := r.served.Load(); v != nil && v.src == p && v.generation == gen {
		return v.out
	}
	out := r.strip(p)
	r.served.Store(&servedView{src: p, generation: gen, out: out})
	return out
}

// strip is Serve without the cache.
func (r *Registry) strip(p *imdp.ParsedMPD) *imdp.ParsedMPD {
	var out *imdp.ParsedMPD
	for pi, period := range p.Periods {
		var kept []*imdp.ParsedAdaptationSet
		changed := false
		for _, as := range period.AdaptationSets {
			key := ASKey{PeriodID: period.ID, ASID: as.ID}
			if !r.isDecrypted(key) {
				kept = append(kept, as)
				continue
			}
			reps := slices.DeleteFunc(slices.Clone(as.Representations), func(rep *imdp.ParsedRepresentation) bool {
				return r.isRefused(key, rep.ID)
			})
			if !as.Protected() && len(reps) == len(as.Representations) {
				kept = append(kept, as)
				continue
			}
			changed = true
			if len(reps) == 0 {
				continue
			}
			clearAS := *as
			clearAS.ContentProtections = nil
			clearAS.RawCPs = nil
			clearAS.ParsedContentProtections = nil
			for i, rep := range reps {
				if len(rep.RawCPs) > 0 || len(rep.ParsedContentProtections) > 0 {
					clearRep := *rep
					clearRep.RawCPs, clearRep.ParsedContentProtections = nil, nil
					reps[i] = &clearRep
				}
			}
			clearAS.Representations = reps
			kept = append(kept, &clearAS)
		}
		if !changed {
			continue
		}
		if out == nil {
			cp := *p
			cp.Periods = append([]*imdp.ParsedPeriod(nil), p.Periods...)
			out = &cp
		}
		periodCopy := *period
		periodCopy.AdaptationSets = kept
		out.Periods[pi] = &periodCopy
	}
	if out == nil {
		return p
	}
	return out
}
