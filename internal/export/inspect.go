package export

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/a840817a/sluice/internal/cenc"
	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/mp4box"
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
	// HLSKey returns the AES-128 key at a key URI from the gateway's own
	// store (keys.json). It must not contact the origin. Nil means the
	// channel holds none.
	HLSKey func(uri string) ([]byte, error)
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
	// For MPEG-TS: the AES-128 key and IV of a ciphertext file, and where
	// the playlist put the segment (90 kHz ticks).
	keyURI string
	iv     []byte
	hint   int64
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
	raw    []byte
	tracks int
	// spec, kind and codec describe the primary track: the first video trak,
	// else the first audio trak, else the first trak.
	spec   mp4mux.TrackSpec
	parsed bool
	kind   string
	codec  string
	// audio is the first audio trak of an init whose primary track is video:
	// the embedded audio of a muxed Representation. Nil when there is none.
	audio *embeddedAudio
	// handlers lists the handler type of every trak, in trak order.
	handlers  []string
	encrypted bool
	prot      []cenc.TrackProtection
	protErr   error
}

// embeddedAudio is what an init says about the audio of a muxed track set.
type embeddedAudio struct {
	codec    string
	language string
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
	p := Preflight{Reasons: []Reason{}, Options: []RepOption{}, Periods: []string{}, Included: []IncludedTrack{}}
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
	v      View
	reps   map[string]*repData
	order  []string // Representation IDs, stable
	inits  map[string]*initInfo
	infoOf map[string]*initInfo // by Representation: its first period's init
	// For MPEG-TS Representations: what the first segments of each Period
	// say, by Representation and Period, and which Representations carry
	// audio the export cannot take.
	tsProbes    map[string]*tsProbe
	brokenAudio map[string]bool
	keyOK       map[string]bool
	periods     []string
}

func newInspection(v View) *inspection {
	in := &inspection{v: v, reps: map[string]*repData{}, inits: map[string]*initInfo{}, infoOf: map[string]*initInfo{},
		tsProbes: map[string]*tsProbe{}, brokenAudio: map[string]bool{}, keyOK: map[string]bool{}}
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
			switch store.FormatOfPath(s.path) {
			case store.FormatTS:
				return "ts"
			case store.FormatWebVTT:
				return "text"
			}
			return "fmp4"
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
		known[s.SegNo] = segment{no: s.SegNo, path: s.Path, initPath: s.InitPath, unpublished: unpublished,
			keyURI: s.KeyURI, iv: s.IV, hint: ticks90k(s.StartPTS, s.Timescale)}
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

	var onDisk map[uint64]store.StoredFile
	if dir != "" {
		onDisk, _ = store.RepFiles(dir)
	}
	var missing []uint64
	probe := func(from, to uint64) { // from..to inclusive
		if from > to {
			return
		}
		for n, count := from, 0; ; n++ {
			if count < maxGapProbe && dir != "" {
				// An MPEG-TS or WebVTT file the index never saw has no sidecar
				// record: its key, IV and place in time are unknown, and the
				// VOD rebuild leaves it out as well.
				if f, ok := onDisk[n]; ok && f.Format.TimedByContainer() {
					known[n] = segment{no: n, path: f.Path, initPath: "", unpublished: true}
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
	if ins, err := mp4mux.ParseInits(parse); err == nil && len(ins) > 0 {
		x.parsed = true
		primary := ins[0]
		for _, c := range ins {
			x.handlers = append(x.handlers, c.Spec.Handler)
		}
		for _, h := range []string{"vide", "soun"} {
			if i := slices.Index(x.handlers, h); i >= 0 {
				primary = ins[i]
				break
			}
		}
		x.spec = primary.Spec
		x.codec = x.originalFormat(primary.TrackID, sampleEntryType(primary.Spec.Stsd))
		switch primary.Spec.Handler {
		case "vide":
			x.kind = "video"
			if i := slices.Index(x.handlers, "soun"); i >= 0 {
				x.audio = &embeddedAudio{
					codec:    x.originalFormat(ins[i].TrackID, sampleEntryType(ins[i].Spec.Stsd)),
					language: ins[i].Spec.Language,
				}
			}
		case "soun":
			x.kind = "audio"
		default:
			x.kind = "unknown"
		}
	}
	return x
}

// originalFormat is the sample entry type of a track as it will be exported:
// the protected entry's original format when the track is encrypted.
func (x *initInfo) originalFormat(trackID uint32, clear string) string {
	for _, tp := range x.prot {
		if tp.TrackID == trackID && tp.OriginalFormat != "" {
			return tp.OriginalFormat
		}
	}
	return clear
}

// sampleEntryType returns the fourcc of an stsd box's first entry.
func sampleEntryType(stsd []byte) string {
	if len(stsd) < 24 {
		return ""
	}
	return string(stsd[20:24])
}

// countTraks counts the trak boxes of an init segment's moov. A malformed
// tail ends the count, not the init.
func countTraks(b []byte) int {
	top, _ := mp4box.Parse(b, 0, len(b))
	n := 0
	for _, t := range top {
		if t.Type != "moov" {
			continue
		}
		kids, _ := mp4box.Children(b, t, 0)
		for _, k := range kids {
			if k.Type == "trak" {
				n++
			}
		}
	}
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
		return nil // judged from the stream, by tsProblem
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
	if info.tracks == 0 || !info.parsed {
		return r(CodeUnsupportedCodec, "its init segment cannot be read as an fMP4 init")
	}
	return nil
}

// encryptionProblem is why an encrypted init cannot be exported, or nil when
// the channel decrypts it on the way out: DASH in key mode decrypt, a scheme
// Export decrypts, and every KID the Representation can need has a key.
func (in *inspection) encryptionProblem(info *initInfo, r func(code, detail string) *Reason) *Reason {
	if info.protErr != nil || len(info.prot) == 0 {
		return r(CodeUnsupportedScheme, "its init segment carries protection this gateway does not understand")
	}
	v := cenc.JudgeInit(info.raw, in.v.Keys)
	if v.Err != nil {
		return r(CodeUnsupportedScheme, "its init segment: "+v.Err.Error())
	}
	if v.Protection == nil {
		return r(CodeUnsupportedScheme, "its init segment carries protection this gateway does not understand")
	}
	if in.v.IsHLS {
		return r(CodeHLSCENC, "CENC-protected HLS is not exported")
	}
	if !in.v.DecryptMode {
		return r(CodePassthroughEncrypted, "the channel stores this content encrypted (key mode passthrough)")
	}
	if len(v.Missing) > 0 {
		kids := make([]string, len(v.Missing))
		for i, kid := range v.Missing {
			kids[i] = kid.String()
		}
		return r(CodeMissingKey, "the channel holds no content key for KID "+strings.Join(kids, ", "))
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
		if rd.format == "ts" {
			pr := in.probeTS(rd, rd.periods[0])
			o.Kind = kindFromMedia(rd.mediaType)
			if info = tsInfo(pr); info != nil {
				in.infoOf[id] = info
				o.Kind, o.Codec = info.kind, info.codec
				o.Width, o.Height, o.Language = info.spec.Width, info.spec.Height, info.spec.Language
				if info.kind == "video" && info.audio != nil {
					o.Muxed, o.AudioCodec = true, info.audio.codec
				}
				if pr.res.AudioStream != nil && pr.roleErr["soun"] != nil {
					in.brokenAudio[id] = true
				}
			}
			for _, rp := range rd.periods {
				for _, s := range rp.segs {
					if s.keyURI != "" {
						o.Encrypted = true
					}
				}
			}
		} else if first.initPath != "" {
			info = in.readInit(first.initPath)
			in.infoOf[id] = info
			o.Kind = info.kind
			if info.kind == "" || info.kind == "unknown" {
				o.Kind = kindFromMedia(rd.mediaType)
			}
			o.Codec, o.Encrypted = info.codec, info.encrypted
			o.Width, o.Height, o.Language = info.spec.Width, info.spec.Height, info.spec.Language
			if info.kind == "video" && info.audio != nil {
				o.Muxed, o.AudioCodec = true, info.audio.codec
			}
		} else {
			o.Kind = kindFromMedia(rd.mediaType)
		}
		if len(rd.ambiguous) > 0 {
			o.Problem = &Reason{Code: CodeRepAmbiguous, RepID: id, PeriodID: rd.ambiguous[0],
				Detail: "the same Representation ID appears in more than one AdaptationSet"}
		} else if rd.format == "ts" {
			for _, rp := range rd.periods {
				if o.Problem = in.tsProblem(rd, in.probeTS(rd, rp), false, rp); o.Problem != nil {
					break
				}
			}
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
// preferred audio (none for a muxed video, whose own audio comes along).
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
	if best.Muxed && !in.brokenAudio[best.RepID] {
		// It brings its own audio; any separate one would replace it.
		sel.AudioReps = []string{}
		return sel
	}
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
	// Every Period of the channel is in scope, not only the video's: one the
	// video lacks is reported below instead of silently left out of the file.
	for _, pid := range in.periods {
		if sel.PeriodID == "" || pid == sel.PeriodID {
			expPeriods = append(expPeriods, pid)
		}
	}
	if len(expPeriods) == 0 {
		add(Reason{Code: CodeRepMissingInPeriod, RepID: video.id, PeriodID: sel.PeriodID, Detail: "the video Representation has no segments in that Period"})
		return
	}

	// Which tracks of each Representation go into the file. The video
	// Representation brings its embedded audio (the first audio trak of its
	// init) unless a separate audio Representation was chosen, which replaces
	// it; a further embedded audio trak is never taken.
	take := make([][]string, len(chosen))
	take[0] = []string{"vide"}
	if first := in.infoOf[video.id]; len(sel.AudioReps) == 0 && first != nil && first.audio != nil {
		take[0] = append(take[0], "soun")
	}
	for i := 1; i < len(chosen); i++ {
		take[i] = []string{"soun"}
	}
	p.Included = in.included(chosen, take)

	// Per-Representation checks, period by period.
	perRep := make([][]*repPeriod, len(chosen))
	for i, rd := range chosen {
		reported := map[string]bool{}
		var prevTS *tsProbe // the probe of rd's previous Period in scope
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
			if rd.format == "ts" {
				embedded := i == 0 && slices.Contains(take[0], "soun")
				probe := in.probeTS(rd, rp)
				if pr := in.tsProblem(rd, probe, embedded, rp); pr != nil && !reported[pr.Code] {
					reported[pr.Code] = true
					add(*pr)
				} else if pr == nil && prevTS != nil && !reported[CodeCodecParamsDiffer] {
					// A codec that changes between Periods cannot share a track.
					for _, role := range take[i] {
						was, now := prevTS.track[role], probe.track[role]
						if was != nil && now != nil && !bytes.Equal(was.Spec.Stsd, now.Spec.Stsd) {
							reported[CodeCodecParamsDiffer] = true
							add(Reason{Code: CodeCodecParamsDiffer, RepID: rd.id, PeriodID: pid,
								Detail: fmt.Sprintf("the %s codec parameters differ from the previous Period's", map[string]string{"vide": "video", "soun": "audio"}[role])})
							break
						}
					}
				}
				prevTS = probe
				continue
			}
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
			} else if pr == nil && !reported[CodeCodecParamsDiffer] {
				if detail := missingTrack(info, take[i]); detail != "" {
					reported[CodeCodecParamsDiffer] = true
					add(Reason{Code: CodeCodecParamsDiffer, RepID: rd.id, PeriodID: pid, Detail: detail})
				}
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
	tsSegs := make([][]TSSeg, len(chosen))
	var firstInit = make([][]byte, len(chosen))
	decrypts := make([]bool, len(chosen)) // some init of the Representation is encrypted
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
			if rd.format == "ts" {
				for _, s := range rp.segs {
					seam := 0
					for _, d := range rp.disc {
						if d <= s.no {
							seam++
						}
					}
					tsSegs[i] = append(tsSegs[i], TSSeg{Stretch: stretch + seam, Path: s.path, KeyURI: s.keyURI, IV: s.iv, Hint: s.hint})
					p.EstimatedBytes += s.size
				}
				continue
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
						if detail := missingTrack(x, take[i]); detail != "" && !segInitReported[CodeCodecParamsDiffer+rd.id] {
							segInitReported[CodeCodecParamsDiffer+rd.id] = true
							add(Reason{Code: CodeCodecParamsDiffer, RepID: rd.id, PeriodID: pid, Detail: detail})
						}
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
		if rd.format == "ts" {
			continue
		}
		if err := in.probeParams(segsOf[i], firstInit[i], take[i]); err != nil {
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
	clock := &tsClock{} // one reference for the timestamps of every TS Representation
	for i, rd := range chosen {
		var src TrackSource = &fmp4Source{init: firstInit[i], segs: segsOf[i], roles: take[i]}
		if rd.format == "ts" {
			src = &tsSource{segs: tsSegs[i], roles: take[i], key: in.v.HLSKey, clock: clock}
		} else if decrypts[i] {
			src = &decryptSource{init: firstInit[i], segs: segsOf[i], roles: take[i], keys: in.v.Keys}
		}
		tracks[i] = planTrack{repID: rd.id, src: src}
	}
	p.plan = &buildPlan{tracks: tracks, readFile: in.v.read}
}

// missingTrack says which of roles the init lacks, or "" when it has them
// all. Roles repeat when a Representation takes several tracks of a handler.
func missingTrack(info *initInfo, roles []string) string {
	for _, role := range roles {
		need := 0
		for _, r := range roles {
			if r == role {
				need++
			}
		}
		have := 0
		for _, h := range info.handlers {
			if h == role {
				have++
			}
		}
		if have < need {
			return fmt.Sprintf("an init segment of this Representation has no %s track, but the first one has", map[string]string{"vide": "video", "soun": "audio"}[role])
		}
	}
	return ""
}

// included lists the tracks the chosen Representations put in the file.
func (in *inspection) included(chosen []*repData, roles [][]string) []IncludedTrack {
	out := []IncludedTrack{}
	for i, rd := range chosen {
		info := in.infoOf[rd.id]
		if info == nil {
			continue
		}
		for _, role := range roles[i] {
			t := IncludedTrack{RepID: rd.id, Kind: info.kind, Codec: info.codec, Language: info.spec.Language}
			if i == 0 && role == "soun" && info.audio != nil {
				t.Kind, t.Codec, t.Language, t.Embedded = "audio", info.audio.codec, info.audio.language, true
			}
			out = append(out, t)
		}
	}
	return out
}

// probeParams plans the first segment of every distinct init of a Representation and
// reports a sample entry change one stsd cannot describe.
func (in *inspection) probeParams(segs []FMP4Seg, first []byte, roles []string) error {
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
		ms = append(ms, mp4mux.FMP4Segment{Stretch: i, Init: s.Init, Load: func(context.Context, bool) ([]byte, error) { return in.v.read(path) }})
	}
	trs, err := mp4mux.NewFMP4Tracks(first, ms, roles)
	if err != nil {
		return nil
	}
	_, err = mp4mux.Plan(context.Background(), trs)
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
		trs, err := t.src.Open(p.plan.readFile)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", t.repID, err)
		}
		out = append(out, trs...)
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
