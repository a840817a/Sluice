package export

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/a840817a/sluice/internal/cenc"
	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/mp4mux"
	"github.com/a840817a/sluice/internal/store"
)

// View is what Inspect may know about a channel. The channel adapter fills
// it; Inspect does no locking of its own, so a caller that needs the stored
// media to hold still takes the channel's media lock first.
type View struct {
	// Running is false when the channel has no runtime.
	Running bool
	// VOD is true when the channel is in VOD mode with its full-history
	// index; Index is that index, never the live one.
	VOD   bool
	Index *index.ChannelIndex
	// DocOrder is the source's period order (presentation.Channel.PeriodDocOrder).
	DocOrder []string
	// IsHLS is true for an HLS source.
	IsHLS bool
	// DecryptMode is true for a DASH channel in key mode decrypt.
	DecryptMode bool
	// Keys looks up the content keys the channel holds. Nil means none.
	// Export decrypts in memory with them; the stored files stay as they are.
	Keys cenc.KeyLookup
	// DefaultAudio lists, in preference order, the audio Representations the
	// source pairs with videoRep (an HLS variant's audio group). Optional.
	DefaultAudio func(videoRep string) []string
	// Free returns the free bytes of the data directory. Optional; nil or an
	// error leaves the disk unchecked.
	Free func() (uint64, error)
	// ReadFile reads a stored file; os.ReadFile when nil.
	ReadFile func(path string) ([]byte, error)
}

func (v View) read(path string) ([]byte, error) {
	if v.ReadFile != nil {
		return v.ReadFile(path)
	}
	return os.ReadFile(path)
}

// diskMargin is the room kept beyond the estimated size: the moov, the
// filesystem's own overhead, and whatever else is writing.
func diskMargin(est int64) int64 { return 64<<20 + est/50 }

// maxGapProbe bounds how many missing numbers of one gap are looked for on
// disk, so a wild numbering cannot turn a preflight into millions of stats.
const maxGapProbe = 100_000

// maxHoleRanges bounds the ranges reported per Representation and Period.
const maxHoleRanges = 200

type segment struct {
	no          uint64
	path        string
	initPath    string
	size        int64
	unpublished bool
}

// repPeriod is one Representation's segments inside one Period.
type repPeriod struct {
	periodID, asID string
	initPath       string
	segs           []segment // by number, holes excluded
	first, last    uint64
	holes          []Range
	holeCount      int
	disc           []uint64 // discontinuity numbers after the first segment
	bytes          int64
}

type repData struct {
	id        string
	mediaType string
	ambiguous []string // periods where it spans AdaptationSets
	periods   []*repPeriod
	format    string // "fmp4", "ts" or "text"
	bytes     int64
	segments  int
}

// initInfo is what an init segment says about its track.
type initInfo struct {
	raw       []byte
	tracks    int
	spec      mp4mux.TrackSpec
	parsed    bool
	kind      string
	codec     string
	encrypted bool
	prot      []cenc.TrackProtection
	protErr   error
}

type buildPlan struct {
	tracks   []planTrack
	readFile func(string) ([]byte, error)
}

type planTrack struct {
	repID string
	src   TrackSource
}

// Inspect evaluates sel against the channel and returns the options, the
// default selection, every reason it cannot be exported, its holes and its
// estimated size. An empty sel.VideoRep evaluates the default selection.
func Inspect(v View, sel Selection) Preflight {
	p := Preflight{Reasons: []Reason{}, Options: []RepOption{}, Periods: []string{}}
	if !v.Running {
		p.Reasons = append(p.Reasons, Reason{Code: CodeChannelNotRunning, Detail: "the channel is not running"})
		return finish(p)
	}
	if !v.VOD || v.Index == nil {
		p.Reasons = append(p.Reasons, Reason{Code: CodeNotVOD, Detail: "only a channel in VOD mode can be exported"})
		return finish(p)
	}
	in := newInspection(v)
	in.options(&p)
	p.Default = in.defaultSelection(p.Options)
	if sel.VideoRep == "" {
		sel = Selection{VideoRep: p.Default.VideoRep, AudioReps: p.Default.AudioReps,
			PeriodID: sel.PeriodID, AllowHoles: sel.AllowHoles}
	}
	sel.AudioReps = dedupe(sel.AudioReps)
	p.Selection = sel
	in.evaluate(&p, sel)
	return finish(p)
}

func finish(p Preflight) Preflight {
	p.Eligible = len(p.Reasons) == 0
	p.Overridable = len(p.Reasons) == 1 && p.Reasons[0].Code == CodeHoles
	if p.Periods == nil {
		p.Periods = []string{}
	}
	return p
}

func dedupe(s []string) []string {
	out := []string{}
	for _, x := range s {
		if !slices.Contains(out, x) {
			out = append(out, x)
		}
	}
	return out
}

// inspection memoizes what one Inspect call reads.
type inspection struct {
	v       View
	reps    map[string]*repData
	order   []string // rep IDs, stable
	inits   map[string]*initInfo
	infoOf  map[string]*initInfo // by rep: its first period's init
	periods []string
}

func newInspection(v View) *inspection {
	in := &inspection{v: v, reps: map[string]*repData{}, inits: map[string]*initInfo{}, infoOf: map[string]*initInfo{}}
	type inv struct {
		mediaType string
		asByPer   map[string]map[string]bool
		committed map[string][]index.SegmentState
		asOrder   string
	}
	invs := map[string]*inv{}
	v.Index.ForEachRep(func(ref index.RepRef, rep *index.RepresentationState) {
		x := invs[ref.RepID]
		if x == nil {
			x = &inv{asByPer: map[string]map[string]bool{}, committed: map[string][]index.SegmentState{}, asOrder: ref.ASID}
			invs[ref.RepID] = x
		}
		if x.mediaType == "" {
			x.mediaType = ref.MediaType
		}
		if ref.ASID < x.asOrder {
			x.asOrder = ref.ASID
		}
		if x.asByPer[ref.PeriodID] == nil {
			x.asByPer[ref.PeriodID] = map[string]bool{}
		}
		x.asByPer[ref.PeriodID][ref.ASID] = true
		x.committed[ref.PeriodID] = append(x.committed[ref.PeriodID], rep.Committed()...)
	})
	ids := make([]string, 0, len(invs))
	for id := range invs {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b string) int {
		return cmp.Or(cmp.Compare(invs[a].asOrder, invs[b].asOrder), cmp.Compare(a, b))
	})
	seenPeriod := map[string]bool{}
	for _, id := range ids {
		x := invs[id]
		rd := &repData{id: id, mediaType: x.mediaType}
		for _, tp := range v.Index.Timeline(id, v.DocOrder) {
			if len(x.asByPer[tp.PeriodID]) > 1 {
				rd.ambiguous = append(rd.ambiguous, tp.PeriodID)
			}
			rp := buildRepPeriod(tp, x.committed[tp.PeriodID])
			rd.periods = append(rd.periods, rp)
			rd.bytes += rp.bytes
			rd.segments += len(rp.segs)
			if !seenPeriod[tp.PeriodID] {
				seenPeriod[tp.PeriodID] = true
				in.periods = append(in.periods, tp.PeriodID)
			}
		}
		if len(rd.periods) == 0 {
			continue
		}
		rd.format = formatOf(rd)
		in.reps[id] = rd
		in.order = append(in.order, id)
	}
	in.periods = index.OrderPeriodIDs(in.periods, v.DocOrder)
	return in
}

func formatOf(rd *repData) string {
	for _, rp := range rd.periods {
		for _, s := range rp.segs {
			switch filepath.Ext(s.path) {
			case store.ExtFMP4:
				return "fmp4"
			case store.ExtTS:
				return "ts"
			case store.ExtVTT:
				return "text"
			}
		}
	}
	for _, rp := range rd.periods {
		if rp.initPath != "" {
			return "fmp4"
		}
	}
	return "fmp4"
}

// buildRepPeriod merges a Timeline period with the segments the index
// committed but has not published, finds the numbers that are on disk
// regardless, and the ones that are not (the holes).
func buildRepPeriod(tp index.TimelinePeriod, committed []index.SegmentState) *repPeriod {
	rp := &repPeriod{periodID: tp.PeriodID, asID: tp.ASID, initPath: tp.InitPath, first: tp.First, last: tp.Last}
	known := map[uint64]segment{}
	add := func(s index.SegmentState, unpublished bool) {
		if s.Path == "" {
			return
		}
		if _, dup := known[s.SegNo]; dup {
			return
		}
		known[s.SegNo] = segment{no: s.SegNo, path: s.Path, initPath: s.InitPath, unpublished: unpublished}
	}
	for _, s := range tp.Segments {
		add(s, false)
	}
	for _, s := range committed {
		if s.Status == index.StatusCommitted {
			add(s, true)
		}
	}
	dir := ""
	switch {
	case tp.InitPath != "":
		dir = filepath.Dir(tp.InitPath)
	default:
		for _, s := range known {
			dir = filepath.Dir(s.path)
			break
		}
	}
	nos := make([]uint64, 0, len(known))
	for n := range known {
		nos = append(nos, n)
	}
	slices.Sort(nos)
	if len(nos) > 0 {
		rp.first = min(rp.first, nos[0])
		rp.last = max(rp.last, nos[len(nos)-1])
	}

	var missing []uint64
	probe := func(from, to uint64) { // from..to inclusive
		if from > to {
			return
		}
		for n, count := from, 0; ; n++ {
			if count < maxGapProbe && dir != "" {
				if path, ok := store.SegmentFile(dir, n); ok {
					known[n] = segment{no: n, path: path, initPath: "", unpublished: true}
				} else {
					missing = append(missing, n)
				}
			} else {
				missing = append(missing, n)
			}
			count++
			if n == to {
				break
			}
		}
	}
	next := rp.first
	for _, n := range nos {
		if n > next {
			probe(next, n-1)
		}
		next = n + 1
	}
	if len(nos) > 0 && next <= rp.last {
		probe(next, rp.last)
	}

	// A published segment whose file is gone is a hole too.
	segs := make([]segment, 0, len(known))
	for _, s := range known {
		segs = append(segs, s)
	}
	slices.SortFunc(segs, func(a, b segment) int { return cmp.Compare(a.no, b.no) })
	kept := segs[:0]
	for _, s := range segs {
		fi, err := os.Stat(s.path)
		if err != nil || fi.IsDir() {
			missing = append(missing, s.no)
			continue
		}
		s.size = fi.Size()
		rp.bytes += s.size
		kept = append(kept, s)
	}
	rp.segs = kept
	slices.Sort(missing)
	rp.holeCount = len(missing)
	for _, n := range missing {
		if k := len(rp.holes); k > 0 && rp.holes[k-1].To+1 == n {
			rp.holes[k-1].To = n
		} else if k < maxHoleRanges {
			rp.holes = append(rp.holes, Range{n, n})
		}
	}
	if len(rp.segs) > 0 {
		firstKept := rp.segs[0].no
		for _, d := range tp.Discontinuities {
			if d > firstKept && d <= rp.last {
				rp.disc = append(rp.disc, d)
			}
		}
	}
	return rp
}

// readInit reads and classifies an init segment, once per path.
func (in *inspection) readInit(path string) *initInfo {
	if x, ok := in.inits[path]; ok {
		return x
	}
	x := &initInfo{}
	in.inits[path] = x
	raw, err := in.v.read(path)
	if err != nil {
		x.protErr = err
		return x
	}
	x.raw = raw
	x.tracks = countTraks(raw)
	x.prot, x.protErr = cenc.ReadInitProtection(raw)
	x.encrypted = len(x.prot) > 0 || bytes.Contains(raw, []byte("encv")) ||
		bytes.Contains(raw, []byte("enca")) || bytes.Contains(raw, []byte("sinf"))
	// The muxer reads the clear form of the init: what the decrypted
	// samples will be described by.
	parse := raw
	if x.protErr == nil && len(x.prot) > 0 {
		if clear, err := cenc.ClearInit(raw); err != nil {
			x.protErr = err
		} else {
			parse = clear
		}
	}
	if x.tracks == 1 {
		if mi, err := mp4mux.ParseInit(parse); err == nil {
			x.parsed = true
			x.spec = mi.Spec
			x.codec = sampleEntryType(mi.Spec.Stsd)
			switch mi.Spec.Handler {
			case "vide":
				x.kind = "video"
			case "soun":
				x.kind = "audio"
			default:
				x.kind = "unknown"
			}
		}
	}
	if len(x.prot) > 0 && x.prot[0].OriginalFormat != "" {
		x.codec = x.prot[0].OriginalFormat
	}
	return x
}

// sampleEntryType returns the fourcc of an stsd box's first entry.
func sampleEntryType(stsd []byte) string {
	if len(stsd) < 24 {
		return ""
	}
	return string(stsd[20:24])
}

// countTraks counts the trak boxes of an init segment's moov.
func countTraks(b []byte) int {
	boxes := func(data []byte, f func(typ string, body []byte)) {
		for len(data) >= 8 {
			size := uint64(binary.BigEndian.Uint32(data))
			typ := string(data[4:8])
			hdr := uint64(8)
			if size == 1 && len(data) >= 16 {
				size, hdr = binary.BigEndian.Uint64(data[8:]), 16
			} else if size == 0 {
				size = uint64(len(data))
			}
			if size < hdr || size > uint64(len(data)) {
				return
			}
			f(typ, data[hdr:size])
			data = data[size:]
		}
	}
	n := 0
	boxes(b, func(typ string, body []byte) {
		if typ == "moov" {
			boxes(body, func(typ string, _ []byte) {
				if typ == "trak" {
					n++
				}
			})
		}
	})
	return n
}

// problem is the first reason a Representation cannot be exported because of
// what its init says, or nil.
func (in *inspection) problem(rd *repData, info *initInfo, rp *repPeriod) *Reason {
	r := func(code, detail string) *Reason {
		return &Reason{Code: code, Detail: detail, RepID: rd.id, PeriodID: rp.periodID}
	}
	switch rd.format {
	case "ts":
		return r(CodeTSUnavailable, "MPEG-TS Representations cannot be exported yet")
	case "text":
		return r(CodeUnsupportedCodec, "subtitle Representations are not exported")
	}
	if info == nil {
		return r(CodeRepMissingInPeriod, "its init segment is not stored")
	}
	if info.raw == nil {
		return r(CodeRepMissingInPeriod, fmt.Sprintf("its init segment cannot be read: %v", info.protErr))
	}
	if info.encrypted {
		if pr := in.encryptionProblem(info, r); pr != nil {
			return pr
		}
	}
	switch {
	case info.tracks > 1:
		return r(CodeUnsupportedCodec, fmt.Sprintf("its init segment carries %d tracks (muxed audio and video), which Export cannot split yet", info.tracks))
	case info.tracks == 0 || !info.parsed:
		return r(CodeUnsupportedCodec, "its init segment cannot be read as a single-track fMP4 init")
	}
	return nil
}

// encryptionProblem is why an encrypted init cannot be exported, or nil when
// the channel decrypts it on the way out: DASH in key mode decrypt, a scheme
// Export decrypts, and every KID the track can need has a key.
func (in *inspection) encryptionProblem(info *initInfo, r func(code, detail string) *Reason) *Reason {
	if info.protErr != nil || len(info.prot) == 0 {
		return r(CodeUnsupportedScheme, "its init segment carries protection this gateway does not understand")
	}
	for _, tp := range info.prot {
		if tp.Scheme != "cenc" && tp.Scheme != "cbcs" {
			return r(CodeUnsupportedScheme, fmt.Sprintf("protection scheme %q is not supported", tp.Scheme))
		}
	}
	if in.v.IsHLS {
		return r(CodeHLSCENC, "CENC-protected HLS is not exported")
	}
	if !in.v.DecryptMode {
		return r(CodePassthroughEncrypted, "the channel stores this content encrypted (key mode passthrough)")
	}
	var missing []string
	for _, tp := range info.prot {
		for _, kid := range tp.KIDs() {
			if in.v.Keys == nil {
				missing = append(missing, kid.String())
			} else if _, ok := in.v.Keys(kid); !ok {
				missing = append(missing, kid.String())
			}
		}
	}
	if len(missing) > 0 {
		return r(CodeMissingKey, "the channel holds no content key for KID "+strings.Join(missing, ", "))
	}
	return nil
}

// options fills p.Options and p.Periods.
func (in *inspection) options(p *Preflight) {
	for _, id := range in.order {
		rd := in.reps[id]
		o := RepOption{RepID: id, Kind: "unknown", Format: rd.format, Bytes: rd.bytes, Segments: rd.segments}
		for _, rp := range rd.periods {
			o.Periods = append(o.Periods, rp.periodID)
		}
		first := rd.periods[0]
		for _, rp := range rd.periods {
			if rp.initPath != "" {
				first = rp
				break
			}
		}
		var info *initInfo
		if first.initPath != "" {
			info = in.readInit(first.initPath)
			in.infoOf[id] = info
			o.Kind = info.kind
			if info.kind == "" || info.kind == "unknown" {
				o.Kind = kindFromMedia(rd.mediaType)
			}
			o.Codec, o.Encrypted = info.codec, info.encrypted
			o.Width, o.Height, o.Language = info.spec.Width, info.spec.Height, info.spec.Language
		} else {
			o.Kind = kindFromMedia(rd.mediaType)
		}
		if len(rd.ambiguous) > 0 {
			o.Problem = &Reason{Code: CodeRepAmbiguous, RepID: id, PeriodID: rd.ambiguous[0],
				Detail: "the same Representation ID appears in more than one AdaptationSet"}
		} else {
			o.Problem = in.problem(rd, info, first)
		}
		o.Selectable = o.Problem == nil
		p.Options = append(p.Options, o)
	}
	p.Periods = in.periods
}

func kindFromMedia(m string) string {
	switch m {
	case index.MediaVideo:
		return "video"
	case index.MediaAudio:
		return "audio"
	}
	return "unknown"
}

// defaultSelection picks the highest quality selectable video and the
// preferred audio.
func (in *inspection) defaultSelection(opts []RepOption) Selection {
	var sel Selection
	var best *RepOption
	for i := range opts {
		o := &opts[i]
		if o.Kind != "video" || !o.Selectable {
			continue
		}
		if best == nil {
			best = o
			continue
		}
		pix, bp := int64(o.Width)*int64(o.Height), int64(best.Width)*int64(best.Height)
		if pix > bp || (pix == bp && o.Bytes > best.Bytes) {
			best = o
		}
	}
	if best == nil {
		return sel
	}
	sel.VideoRep = best.RepID
	audio := func(id string) bool {
		for _, o := range opts {
			if o.RepID == id {
				return o.Kind == "audio" && o.Selectable
			}
		}
		return false
	}
	if in.v.DefaultAudio != nil {
		for _, id := range in.v.DefaultAudio(best.RepID) {
			if audio(id) {
				sel.AudioReps = []string{id}
				return sel
			}
		}
	}
	for _, o := range opts {
		if o.Kind == "audio" && o.Selectable {
			sel.AudioReps = []string{o.RepID}
			return sel
		}
	}
	sel.AudioReps = []string{}
	return sel
}

// evaluate checks sel and fills reasons, holes, the estimate and the build
// plan of p.
func (in *inspection) evaluate(p *Preflight, sel Selection) {
	type role struct {
		id   string
		kind string
	}
	roles := []role{{sel.VideoRep, "video"}}
	for _, a := range sel.AudioReps {
		roles = append(roles, role{a, "audio"})
	}
	add := func(r Reason) { p.Reasons = append(p.Reasons, r) }

	var chosen []*repData
	bad := false
	for _, ro := range roles {
		rd := in.reps[ro.id]
		if rd == nil {
			add(Reason{Code: CodeRepUnknown, RepID: ro.id, Detail: "no such Representation"})
			bad = true
			continue
		}
		if len(rd.ambiguous) > 0 {
			add(Reason{Code: CodeRepAmbiguous, RepID: rd.id, PeriodID: rd.ambiguous[0],
				Detail: "the same Representation ID appears in more than one AdaptationSet"})
			bad = true
			continue
		}
		var opt RepOption
		for _, o := range p.Options {
			if o.RepID == ro.id {
				opt = o
			}
		}
		if opt.Kind != ro.kind {
			add(Reason{Code: CodeRepUnknown, RepID: ro.id, Detail: fmt.Sprintf("it is a %s Representation, not %s", opt.Kind, ro.kind)})
			bad = true
			continue
		}
		chosen = append(chosen, rd)
	}
	if bad {
		return
	}

	video := chosen[0]
	var expPeriods []string
	for _, rp := range video.periods {
		if sel.PeriodID == "" || rp.periodID == sel.PeriodID {
			expPeriods = append(expPeriods, rp.periodID)
		}
	}
	if len(expPeriods) == 0 {
		add(Reason{Code: CodeRepMissingInPeriod, RepID: video.id, PeriodID: sel.PeriodID, Detail: "the video Representation has no segments in that Period"})
		return
	}

	// Per-rep checks, period by period.
	perRep := make([][]*repPeriod, len(chosen))
	for i, rd := range chosen {
		reported := map[string]bool{}
		for _, pid := range expPeriods {
			var rp *repPeriod
			for _, c := range rd.periods {
				if c.periodID == pid {
					rp = c
				}
			}
			if rp == nil {
				add(Reason{Code: CodeRepMissingInPeriod, RepID: rd.id, PeriodID: pid, Detail: "it has no segments in this Period"})
				continue
			}
			perRep[i] = append(perRep[i], rp)
			var info *initInfo
			if rp.initPath != "" {
				info = in.readInit(rp.initPath)
			}
			if rd.format == "fmp4" && info == nil {
				add(Reason{Code: CodeRepMissingInPeriod, RepID: rd.id, PeriodID: pid, Detail: "its init segment is not stored"})
				continue
			}
			if pr := in.problem(rd, info, rp); pr != nil && !reported[pr.Code] {
				reported[pr.Code] = true
				add(*pr)
			}
		}
	}
	if len(p.Reasons) > 0 {
		return
	}

	// Holes, size and the discontinuity seams of each Period.
	var holes []Hole
	stretch := 0
	tracks := make([]planTrack, len(chosen))
	segsOf := make([][]FMP4Seg, len(chosen))
	var firstInit = make([][]byte, len(chosen))
	decrypts := make([]bool, len(chosen)) // some init of the track is encrypted
	segInitReported := map[string]bool{}
	for pi, pid := range expPeriods {
		counts := make([]int, len(chosen))
		for i := range chosen {
			counts[i] = len(perRep[i][pi].disc)
		}
		for i := 1; i < len(counts); i++ {
			if counts[i] != counts[0] {
				add(Reason{Code: CodeDiscontinuityMismatch, PeriodID: pid, Detail: fmt.Sprintf(
					"%s has %d discontinuities and %s has %d in this Period", chosen[0].id, counts[0], chosen[i].id, counts[i])})
				break
			}
		}
		for i, rd := range chosen {
			rp := perRep[i][pi]
			if rp.holeCount > 0 {
				holes = append(holes, Hole{RepID: rd.id, PeriodID: pid, Count: rp.holeCount, Ranges: rp.holes})
			}
			info := in.readInit(rp.initPath)
			if firstInit[i] == nil {
				firstInit[i] = info.raw
			}
			if info.encrypted {
				decrypts[i] = true
			}
			for _, s := range rp.segs {
				seam := 0
				for _, d := range rp.disc {
					if d <= s.no {
						seam++
					}
				}
				init := info.raw
				if s.initPath != "" && s.initPath != rp.initPath {
					if x := in.readInit(s.initPath); x.raw != nil {
						init = x.raw
						if x.encrypted {
							decrypts[i] = true
							if pr := in.encryptionProblem(x, func(code, detail string) *Reason {
								return &Reason{Code: code, Detail: detail, RepID: rd.id, PeriodID: pid}
							}); pr != nil && !segInitReported[pr.Code+rd.id] {
								segInitReported[pr.Code+rd.id] = true
								add(*pr)
							}
						}
					}
				}
				segsOf[i] = append(segsOf[i], FMP4Seg{Stretch: stretch + seam, Init: init, Path: s.path})
				p.EstimatedBytes += s.size
			}
		}
		stretch += 1 + counts[0]
	}
	p.Holes = holes
	if len(p.Reasons) > 0 {
		return
	}
	if len(holes) > 0 && !sel.AllowHoles {
		n := 0
		for _, h := range holes {
			n += h.Count
		}
		add(Reason{Code: CodeHoles, Detail: fmt.Sprintf("%d segments are missing between the first and last stored", n)})
	}

	// Codec parameters that change between Periods are found by planning the
	// first segment of each distinct init, which is cheap.
	for i, rd := range chosen {
		if err := in.probeParams(segsOf[i], firstInit[i]); err != nil {
			add(Reason{Code: CodeCodecParamsDiffer, RepID: rd.id, Detail: err.Error()})
		}
	}

	if in.v.Free != nil {
		if free, err := in.v.Free(); err == nil {
			p.FreeBytes = free
			if need := p.EstimatedBytes + diskMargin(p.EstimatedBytes); int64(min(free, 1<<62)) < need {
				add(Reason{Code: CodeDiskInsufficient, Detail: fmt.Sprintf("about %d bytes are needed and %d are free", need, free)})
			}
		}
	}

	if len(p.Reasons) > 0 {
		return
	}
	for i, rd := range chosen {
		var src TrackSource = &fmp4Source{init: firstInit[i], segs: segsOf[i]}
		if decrypts[i] {
			src = &decryptSource{init: firstInit[i], segs: segsOf[i], keys: in.v.Keys}
		}
		tracks[i] = planTrack{repID: rd.id, src: src}
	}
	p.plan = &buildPlan{tracks: tracks, readFile: in.v.read}
}

// probeParams plans the first segment of every distinct init of a track and
// reports a sample entry change one stsd cannot describe.
func (in *inspection) probeParams(segs []FMP4Seg, first []byte) error {
	var pick []FMP4Seg
	var cur []byte
	for _, s := range segs {
		if cur == nil || !bytes.Equal(s.Init, cur) {
			cur = s.Init
			s.Init = clearOrSame(s.Init)
			pick = append(pick, s)
		}
	}
	first = clearOrSame(first)
	if len(pick) < 2 {
		return nil
	}
	var ms []mp4mux.FMP4Segment
	for i, s := range pick {
		path := s.Path
		ms = append(ms, mp4mux.FMP4Segment{Stretch: i, Init: s.Init, Load: func(context.Context) ([]byte, error) { return in.v.read(path) }})
	}
	tr, err := mp4mux.NewFMP4Track(first, ms)
	if err != nil {
		return nil
	}
	_, err = mp4mux.Plan(context.Background(), []mp4mux.Track{tr})
	var me *mp4mux.Error
	if errors.As(err, &me) && me.Code == mp4mux.CodeCodecParamsDiffer {
		return err
	}
	return nil
}

// Tracks builds the mp4mux tracks of an eligible Preflight, video first.
func (p Preflight) Tracks() ([]mp4mux.Track, error) {
	if p.plan == nil {
		return nil, errors.New("export: the selection is not eligible")
	}
	out := make([]mp4mux.Track, 0, len(p.plan.tracks))
	for _, t := range p.plan.tracks {
		tr, err := t.src.Open(p.plan.readFile)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", t.repID, err)
		}
		out = append(out, tr)
	}
	return out, nil
}

// FormatReasons renders reasons for a log or an error message.
func FormatReasons(rs []Reason) string {
	parts := make([]string, 0, len(rs))
	for _, r := range rs {
		s := r.Code
		if r.RepID != "" {
			s += " (" + r.RepID + ")"
		}
		parts = append(parts, s)
	}
	sort.Strings(parts)
	return strings.Join(parts, ", ")
}

// clearOrSame returns the clear form of an init segment, or init itself when
// it is clear or cannot be rewritten.
func clearOrSame(init []byte) []byte {
	if c, err := cenc.ClearInit(init); err == nil {
		return c
	}
	return init
}
