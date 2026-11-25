package export

import (
	"fmt"
	"slices"

	"github.com/a840817a/sluice/internal/mp4mux"
	"github.com/a840817a/sluice/internal/store"
)

// repFormat is what Inspect knows about one stored format of Representation:
// what it holds, why a Period of it cannot be exported, and how to read it.
// Inspect keeps what does not depend on the format: the selection, the
// Periods in scope, discontinuities, holes and the disk.
type repFormat interface {
	// name is the format as an option shows it: "fmp4", "ts" or "text".
	name() string
	// describe is what the Representation holds, as its first Period says.
	describe() repInfo
	// problem is the first reason rp cannot be exported, or nil. roles are
	// the handler types the export takes from it ("vide", "soun"); a track
	// they name that rp lacks is a problem, and nil roles check none.
	problem(rp *repPeriod, roles []string) *Reason
	// source builds the TrackSource of segs, or says why the Periods they
	// span cannot share one track.
	source(segs []stretchSeg, roles []string) (TrackSource, *Reason)
}

// repInfo is what a Representation holds.
type repInfo struct {
	kind, codec string
	spec        mp4mux.TrackSpec
	// audio is the embedded audio of a muxed video Representation.
	audio *embeddedAudio
	// encrypted is whether its stored files are ciphertext; audioBroken is
	// whether its embedded audio is one the export cannot take.
	encrypted, audioBroken bool
}

// stretchSeg is one stored segment of an export, the stretch of the file it
// goes to, and the Period it comes from.
type stretchSeg struct {
	segment
	stretch int
	rp      *repPeriod
}

// formatOf picks rd's format from its first stored segment.
func (in *inspection) formatOf(rd *repData) repFormat {
	for _, rp := range rd.periods {
		for _, s := range rp.segs {
			switch store.FormatOfPath(s.path) {
			case store.FormatTS:
				return &tsRep{in: in, rd: rd}
			case store.FormatWebVTT:
				return &textRep{rd: rd}
			}
			return &fmp4Rep{in: in, rd: rd}
		}
	}
	return &fmp4Rep{in: in, rd: rd}
}

// ambiguousReason is why rd cannot be exported because its ID names more than
// one AdaptationSet, or nil.
func ambiguousReason(rd *repData) *Reason {
	if len(rd.ambiguous) == 0 {
		return nil
	}
	return &Reason{Code: CodeRepAmbiguous, RepID: rd.id, PeriodID: rd.ambiguous[0],
		Detail: "the same Representation ID appears in more than one AdaptationSet"}
}

// seam is how many of rp's discontinuities come at or before segment no.
func (rp *repPeriod) seam(no uint64) int {
	n := 0
	for _, d := range rp.disc {
		if d <= no {
			n++
		}
	}
	return n
}

// fmp4Rep is a Representation stored as fMP4: an init per Period, and
// possibly a new one from a segment on.
type fmp4Rep struct {
	in   *inspection
	rd   *repData
	info *repInfo
}

func (f *fmp4Rep) name() string { return "fmp4" }

// first is the init of rd's first Period that has one, or nil.
func (f *fmp4Rep) first() *initInfo {
	for _, rp := range f.rd.periods {
		if rp.initPath != "" {
			return f.in.readInit(rp.initPath)
		}
	}
	return nil
}

func (f *fmp4Rep) describe() repInfo {
	if f.info != nil {
		return *f.info
	}
	d := repInfo{kind: kindFromMedia(f.rd.mediaType)}
	if x := f.first(); x != nil {
		if x.kind != "" && x.kind != "unknown" {
			d.kind = x.kind
		}
		d.codec, d.spec, d.encrypted = x.codec, x.spec, x.encrypted()
		if x.kind == "video" {
			d.audio = x.audio
		}
	}
	f.info = &d
	return d
}

func (f *fmp4Rep) problem(rp *repPeriod, roles []string) *Reason {
	r := func(code, detail string) *Reason {
		return &Reason{Code: code, Detail: detail, RepID: f.rd.id, PeriodID: rp.periodID}
	}
	if rp.initPath == "" {
		return r(CodeRepMissingInPeriod, "its init segment is not stored")
	}
	paths := []string{rp.initPath}
	for _, s := range rp.segs {
		if s.initPath != "" && !slices.Contains(paths, s.initPath) {
			paths = append(paths, s.initPath)
		}
	}
	for _, path := range paths {
		x := f.in.readInit(path)
		if x.raw == nil {
			return r(CodeRepMissingInPeriod, fmt.Sprintf("its init segment cannot be read: %v", x.readErr))
		}
		if x.encrypted() {
			if pr := f.in.encryptionProblem(x, r); pr != nil {
				return pr
			}
		}
		if !x.parsed {
			return r(CodeUnsupportedCodec, "its init segment cannot be read as an fMP4 init")
		}
		if len(roles) > 0 {
			if detail := missingTrack(x, roles); detail != "" {
				return r(CodeCodecParamsDiffer, detail)
			}
		}
	}
	return nil
}

func (f *fmp4Rep) source(segs []stretchSeg, roles []string) (TrackSource, *Reason) {
	first := f.first()
	if len(segs) > 0 {
		first = f.in.readInit(segs[0].rp.initPath)
	}
	fs := make([]fmp4Seg, len(segs))
	for i, s := range segs {
		init := s.initPath
		if init == "" {
			init = s.rp.initPath
		}
		fs[i] = fmp4Seg{stretch: s.stretch, init: f.in.readInit(init), path: s.path}
	}
	if err := f.in.probeParams(fs, first, roles); err != nil {
		return nil, &Reason{Code: CodeCodecParamsDiffer, RepID: f.rd.id, Detail: err.Error()}
	}
	return &fmp4Source{first: first, segs: fs, roles: roles, keys: f.in.v.Keys}, nil
}

// tsRep is a Representation stored as MPEG-TS, judged from the first
// segments of each Period.
type tsRep struct {
	in   *inspection
	rd   *repData
	info *repInfo
}

func (t *tsRep) name() string { return "ts" }

func (t *tsRep) describe() repInfo {
	if t.info != nil {
		return *t.info
	}
	d := repInfo{kind: kindFromMedia(t.rd.mediaType)}
	pr := t.in.probeTS(t.rd, t.rd.periods[0])
	if x := tsInfo(pr); x != nil {
		d.kind, d.codec, d.spec, d.audio = x.kind, x.codec, x.spec, x.audio
		d.audioBroken = pr.res.AudioStream != nil && pr.roleErr["soun"] != nil
	}
	for _, rp := range t.rd.periods {
		for _, s := range rp.segs {
			if s.keyURI != "" {
				d.encrypted = true
			}
		}
	}
	t.info = &d
	return d
}

// problem takes the embedded audio of a video Representation to be wanted
// when roles name "soun".
func (t *tsRep) problem(rp *repPeriod, roles []string) *Reason {
	return t.in.tsProblem(t.rd, t.in.probeTS(t.rd, rp), slices.Contains(roles, "soun"), rp)
}

func (t *tsRep) source(segs []stretchSeg, roles []string) (TrackSource, *Reason) {
	ts := make([]TSSeg, len(segs))
	var prev *repPeriod
	var differ *Reason
	for i, s := range segs {
		ts[i] = TSSeg{Stretch: s.stretch, Path: s.path, KeyURI: s.keyURI, IV: s.iv, Hint: s.hint}
		if s.rp == prev {
			continue
		}
		if prev != nil && differ == nil {
			differ = t.codecChange(prev, s.rp, roles)
		}
		prev = s.rp
	}
	if differ != nil {
		return nil, differ
	}
	return &tsSource{segs: ts, roles: roles, key: t.in.v.HLSKey, clock: t.in.clock}, nil
}

// codecChange is why rp cannot continue the track of was, the Period before
// it: a codec that changes between Periods cannot share a track.
func (t *tsRep) codecChange(was, rp *repPeriod, roles []string) *Reason {
	a, b := t.in.probeTS(t.rd, was), t.in.probeTS(t.rd, rp)
	for _, role := range roles {
		x, y := a.track[role], b.track[role]
		if x != nil && y != nil && !slices.Equal(x.Spec.Stsd, y.Spec.Stsd) {
			return &Reason{Code: CodeCodecParamsDiffer, RepID: t.rd.id, PeriodID: rp.periodID,
				Detail: fmt.Sprintf("the %s codec parameters differ from the previous Period's", map[string]string{"vide": "video", "soun": "audio"}[role])}
		}
	}
	return nil
}

// textRep is a subtitle Representation, which is not exported.
type textRep struct{ rd *repData }

func (x *textRep) name() string { return "text" }

func (x *textRep) describe() repInfo { return repInfo{kind: kindFromMedia(x.rd.mediaType)} }

func (x *textRep) problem(rp *repPeriod, _ []string) *Reason {
	return &Reason{Code: CodeUnsupportedCodec, Detail: "subtitle Representations are not exported", RepID: x.rd.id, PeriodID: rp.periodID}
}

func (x *textRep) source([]stretchSeg, []string) (TrackSource, *Reason) {
	return nil, &Reason{Code: CodeUnsupportedCodec, Detail: "subtitle Representations are not exported", RepID: x.rd.id}
}
