// Package tsdemux reads one MPEG-TS segment into the samples of its first
// video and first audio stream, as mp4mux fragments, without re-encoding.
//
// It is used by Export only (ADR-0011); ingest and playback never change a
// segment's encoding or container (ADR-0001). The transport layer is mediacommon's mpegts.Reader;
// this package adds what it lacks: the programme map is read first (with
// go-astits) to name each stream, detect SAMPLE-AES and say which codec is
// unsupported; the map is then rewritten to list only the wanted streams that
// the segment actually carries, so a declared stream without a packet cannot
// make the reader fail; the 33-bit timestamps are unwrapped; E-AC-3 and AC-3
// syncframes are split; and the sample entries (avcC, hvcC, esds, dac3, dec3)
// are built from the bitstream.
package tsdemux

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/ac3"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/eac3"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg1audio"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts/codecs"

	"github.com/a840817a/sluice/internal/mp4mux"
)

// Codec labels of the supported streams. They are the sample entry's
// fourcc, except MP3, which the file stores as mp4a.
const (
	CodecH264 = "avc1"
	CodecH265 = "hvc1"
	CodecAAC  = "mp4a"
	CodecMP3  = "mp3"
	CodecAC3  = "ac-3"
	CodecEAC3 = "ec-3"
)

// ClockRate is the timescale of video tracks and of the timestamps in
// Options and Result: the 90 kHz clock of MPEG-TS.
const ClockRate = 90000

const wrap = int64(1) << 33

// UnsupportedError names a stream whose codec cannot be exported.
type UnsupportedError struct{ Name string }

func (e *UnsupportedError) Error() string { return "unsupported codec " + e.Name }

// Stream is what the programme map says about one stream.
type Stream struct {
	PID      uint16
	Codec    string // a Codec label; empty when unsupported
	Language string
}

// Track is the samples of one stream in one segment.
type Track struct {
	Kind     string // "vide" or "soun"
	Codec    string
	Language string
	// Spec describes the stream as this segment's bitstream does. It is nil
	// when the segment carries no parameter set (a video segment that does
	// not repeat SPS and PPS).
	Spec *mp4mux.TrackSpec
	Frag mp4mux.Fragment
}

// Result is what one segment holds.
type Result struct {
	// SampleAES is true when the programme map lists SAMPLE-AES streams;
	// only the streams are filled then.
	SampleAES bool
	// VideoStream and AudioStream are the first stream of each kind the
	// programme map lists, or nil.
	VideoStream, AudioStream *Stream
	// VideoErr and AudioErr are *UnsupportedError when that stream was
	// asked for and is not supported.
	VideoErr, AudioErr error
	// Video and Audio are nil when not asked for, unsupported, or absent
	// from the segment.
	Video, Audio *Track
	// Anchor is the raw (33-bit) timestamp the unwrapping started from,
	// when Options.HasRef was false.
	Anchor int64
}

// Options says what Demux should return.
type Options struct {
	Video, Audio bool
	// Payload false leaves Fragment.Data nil and skips copying samples.
	Payload bool
	// HasRef says Ref is the 90 kHz time, on the unwrapped clock, that this
	// segment's timestamps are placed near. Without it the first timestamp
	// of the segment is the reference and is reported as Result.Anchor.
	HasRef bool
	Ref    int64
}

// Demux reads data. It modifies data in place (the programme map is
// rewritten), so the caller must own the buffer.
func Demux(data []byte, o Options) (*Result, error) {
	info, err := readPMT(data)
	if err != nil {
		return nil, err
	}
	res := &Result{}
	var vs, as *elementary
	for i := range info.streams {
		e := &info.streams[i]
		if e.sampleAES {
			res.SampleAES = true
		}
		if e.kind == "vide" && vs == nil {
			vs = e
		}
		if e.kind == "soun" && as == nil {
			as = e
		}
	}
	stream := func(e *elementary) *Stream {
		if e == nil {
			return nil
		}
		return &Stream{PID: e.pid, Codec: e.codec, Language: e.lang}
	}
	res.VideoStream, res.AudioStream = stream(vs), stream(as)
	if res.SampleAES {
		return res, nil
	}

	present := scanPackets(data)
	var keep []elementary
	want := func(e *elementary, asked bool, errp *error) bool {
		if e == nil || !asked {
			return false
		}
		if e.unsupported != "" {
			*errp = &UnsupportedError{Name: e.unsupported}
			return false
		}
		if !present[e.pid] {
			return false
		}
		keep = append(keep, *e)
		return true
	}
	wantV := want(vs, o.Video, &res.VideoErr)
	wantA := want(as, o.Audio, &res.AudioErr)
	if !wantV && !wantA {
		return res, nil
	}
	keepOnly(data, info, keep)

	rd := &mpegts.Reader{R: bytes.NewReader(data)}
	if err := rd.Initialize(); err != nil {
		return nil, fmt.Errorf("tsdemux: %w", err)
	}
	rd.OnDecodeError(func(error) {})
	byPID := map[uint16]*mpegts.Track{}
	for _, t := range rd.Tracks() {
		byPID[t.PID] = t
	}

	c := &clock{o: o}
	var vc *videoCollector
	var ac *audioCollector
	if wantV {
		t := byPID[vs.pid]
		if t == nil {
			return nil, fmt.Errorf("tsdemux: %s missing from the reader", vs)
		}
		vc = &videoCollector{c: c, o: o}
		switch t.Codec.(type) {
		case *codecs.H264:
			rd.OnDataH264(t, vc.add)
		case *codecs.H265:
			vc.h265 = true
			rd.OnDataH265(t, vc.add)
		default:
			return nil, fmt.Errorf("tsdemux: %s is not the video the programme map announced", vs)
		}
	}
	if wantA {
		t := byPID[as.pid]
		if t == nil {
			return nil, fmt.Errorf("tsdemux: %s missing from the reader", as)
		}
		ac = &audioCollector{c: c, o: o}
		switch cd := t.Codec.(type) {
		case *codecs.MPEG4Audio:
			ac.codec = CodecAAC
			ac.aac = &cd.Config
			rd.OnDataMPEG4Audio(t, ac.addAAC)
		case *codecs.MPEG1Audio:
			ac.codec = CodecMP3
			rd.OnDataMPEG1Audio(t, ac.addMP3)
		case *codecs.AC3:
			ac.codec = CodecAC3
			rd.OnDataAC3(t, ac.addAC3)
		case *codecs.EAC3:
			ac.codec = CodecEAC3
			rd.OnDataEAC3(t, ac.addEAC3)
		default:
			return nil, fmt.Errorf("tsdemux: %s is not the audio the programme map announced", as)
		}
	}
	for {
		err := rd.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			if errors.Is(err, io.ErrUnexpectedEOF) {
				break
			}
			return nil, fmt.Errorf("tsdemux: %w", err)
		}
	}
	if vc != nil && vc.err != nil {
		return nil, vc.err
	}
	if ac != nil && ac.err != nil {
		var ue *UnsupportedError
		if errors.As(ac.err, &ue) {
			res.AudioErr = ue
			ac = nil
		} else {
			return nil, ac.err
		}
	}
	if vc != nil {
		if res.Video, err = vc.track(vs.lang); err != nil {
			return nil, err
		}
	}
	if ac != nil {
		if res.Audio, err = ac.track(as.lang); err != nil {
			return nil, err
		}
	}
	res.Anchor = c.anchor
	return res, nil
}

// clock unwraps the 33-bit timestamps near a reference.
type clock struct {
	o      Options
	set    bool
	ref    int64
	anchor int64
}

func (c *clock) unwrap(ts int64) int64 {
	if !c.set {
		c.set = true
		if c.o.HasRef {
			c.ref = c.o.Ref
		} else {
			c.ref, c.anchor = ts, ts
		}
	}
	d := (ts - c.ref) & (wrap - 1)
	if d >= wrap/2 {
		d -= wrap
	}
	return c.ref + d
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

// --- video ---

type videoCollector struct {
	c    *clock
	o    Options
	h265 bool
	err  error

	dts, pts []int64
	sizes    []uint32
	sync     []bool
	data     []byte
	vps, sps [][]byte
	pps      [][]byte
}

func addUnique(set [][]byte, n []byte) [][]byte {
	for _, x := range set {
		if bytes.Equal(x, n) {
			return set
		}
	}
	return append(set, append([]byte(nil), n...))
}

func (v *videoCollector) add(pts, dts int64, au [][]byte) error {
	var size uint32
	start := len(v.data)
	kept := 0
	for _, n := range au {
		if len(n) == 0 {
			continue
		}
		if v.h265 {
			switch h265.NALUType(n[0] >> 1 & 0x3F) {
			case h265.NALUType_VPS_NUT:
				v.vps = addUnique(v.vps, n)
				continue
			case h265.NALUType_SPS_NUT:
				v.sps = addUnique(v.sps, n)
				continue
			case h265.NALUType_PPS_NUT:
				v.pps = addUnique(v.pps, n)
				continue
			case h265.NALUType_AUD_NUT:
				continue
			}
		} else {
			switch h264.NALUType(n[0] & 0x1F) {
			case h264.NALUTypeSPS:
				v.sps = addUnique(v.sps, n)
				continue
			case h264.NALUTypePPS:
				v.pps = addUnique(v.pps, n)
				continue
			case h264.NALUTypeAccessUnitDelimiter:
				continue
			}
		}
		kept++
		size += 4 + uint32(len(n))
		if v.o.Payload {
			v.data = append(v.data, byte(len(n)>>24), byte(len(n)>>16), byte(len(n)>>8), byte(len(n)))
			v.data = append(v.data, n...)
		}
	}
	if kept == 0 {
		v.data = v.data[:start]
		return nil
	}
	v.dts = append(v.dts, v.c.unwrap(dts))
	v.pts = append(v.pts, v.c.unwrap(pts))
	v.sizes = append(v.sizes, size)
	if v.h265 {
		v.sync = append(v.sync, h265.IsRandomAccess(au))
	} else {
		v.sync = append(v.sync, h264.IsRandomAccess(au))
	}
	return nil
}

func (v *videoCollector) track(lang string) (*Track, error) {
	t := &Track{Kind: "vide", Codec: CodecH264, Language: lang}
	if v.h265 {
		t.Codec = CodecH265
	}
	n := len(v.dts)
	if n == 0 {
		return nil, nil
	}
	f := mp4mux.Fragment{BaseDTS: v.dts[0], Samples: make([]mp4mux.Sample, n)}
	off := 0
	var last uint32
	for i := range n {
		var dur uint32
		if i+1 < n {
			d := v.dts[i+1] - v.dts[i]
			if d < 0 || d > 1<<31 {
				return nil, fmt.Errorf("tsdemux: decode time runs backwards by %d ticks at sample %d", -d, i+1)
			}
			dur = uint32(d)
			last = dur
		} else if last != 0 {
			dur = last
		} else {
			dur = ClockRate / 25
		}
		f.Samples[i] = mp4mux.Sample{Size: v.sizes[i], Dur: dur, CTS: v.pts[i] - v.dts[i], Sync: v.sync[i], Off: off}
		off += int(v.sizes[i])
	}
	if v.o.Payload {
		f.Data = v.data
	}
	t.Frag = f
	if len(v.sps) > 0 && len(v.pps) > 0 {
		var st []byte
		var w, h int
		var err error
		if v.h265 {
			st, w, h, err = hevcStsd(v.vps, v.sps, v.pps)
		} else {
			st, w, h, err = avcStsd(v.sps, v.pps)
		}
		if err != nil {
			return nil, err
		}
		t.Spec = &mp4mux.TrackSpec{Handler: "vide", Timescale: ClockRate, Width: uint32(w), Height: uint32(h), Language: lang, Stsd: st}
	}
	return t, nil
}

// --- audio ---

type audioCollector struct {
	c     *clock
	o     Options
	codec string
	err   error

	aac *mpeg4audio.AudioSpecificConfig
	ec3 *ec3Params

	rate, channels int
	stsd           []byte

	started bool
	base    int64 // first frame's decode time, in sample-rate ticks
	cursor  int64
	durs    []uint32
	sizes   []uint32
	data    []byte
}

// place registers a PES whose first frame starts at pts (90 kHz, unwrapped)
// and returns nothing; frames follow through push.
func (a *audioCollector) place(pts90k int64) {
	t := floorDiv(pts90k*int64(a.rate)+ClockRate/2, ClockRate)
	if !a.started {
		a.started = true
		a.base, a.cursor = t, t
		return
	}
	// Timestamps of a PES that jitter by a tick or two are ignored; a real
	// gap or overlap moves the timeline by changing the last frame's length.
	if diff := t - a.cursor; len(a.durs) > 0 {
		if abs := max(diff, -diff); abs*2 >= int64(a.durs[len(a.durs)-1]) {
			nd := int64(a.durs[len(a.durs)-1]) + diff
			if nd < 0 {
				nd = 0
			}
			a.durs[len(a.durs)-1] = uint32(nd)
			a.cursor = t
		}
	}
}

func (a *audioCollector) push(frame []byte, dur uint32) {
	a.sizes = append(a.sizes, uint32(len(frame)))
	a.durs = append(a.durs, dur)
	a.cursor += int64(dur)
	if a.o.Payload {
		a.data = append(a.data, frame...)
	}
}

func (a *audioCollector) addAAC(pts int64, aus [][]byte) error {
	if a.rate == 0 {
		cfg := a.aac
		a.rate = cfg.SampleRate
		switch {
		case cfg.ChannelConfig >= 1 && cfg.ChannelConfig <= 6:
			a.channels = int(cfg.ChannelConfig)
		case cfg.ChannelConfig == 7:
			a.channels = 8
		default:
			a.channels = 2
		}
		asc, err := cfg.Marshal()
		if err != nil {
			a.err = fmt.Errorf("tsdemux: AudioSpecificConfig: %w", err)
			return a.err
		}
		a.stsd = aacStsd(asc, a.channels, a.rate)
	}
	a.place(a.c.unwrap(pts))
	for _, au := range aus {
		a.push(au, 1024)
	}
	return nil
}

func (a *audioCollector) addMP3(pts int64, frames [][]byte) error {
	if len(frames) == 0 {
		return nil
	}
	var h mpeg1audio.FrameHeader
	if err := h.Unmarshal(frames[0]); err != nil {
		return nil
	}
	if h.Layer != 3 {
		a.err = &UnsupportedError{Name: fmt.Sprintf("mpeg audio layer %d", h.Layer)}
		return a.err
	}
	if a.rate == 0 {
		a.rate = h.SampleRate
		a.channels = 2
		if h.ChannelMode == mpeg1audio.ChannelModeMono {
			a.channels = 1
		}
		a.stsd = mp3Stsd(a.channels, a.rate)
	}
	a.place(a.c.unwrap(pts))
	for _, f := range frames {
		a.push(f, uint32(h.SampleCount()))
	}
	return nil
}

func (a *audioCollector) addAC3(pts int64, pes []byte) error {
	if a.rate == 0 {
		var si ac3.SyncInfo
		if si.Unmarshal(pes) != nil {
			return nil
		}
		a.rate = si.SampleRate()
	}
	a.place(a.c.unwrap(pts))
	for len(pes) > 0 {
		var si ac3.SyncInfo
		if si.Unmarshal(pes) != nil {
			break
		}
		size := si.FrameSize()
		if size > len(pes) {
			break
		}
		if a.stsd == nil {
			var bsi ac3.BSI
			if err := bsi.Unmarshal(pes[5:]); err != nil {
				a.err = fmt.Errorf("tsdemux: AC-3 header: %w", err)
				return a.err
			}
			a.channels = bsi.ChannelCount()
			a.stsd = ac3Stsd(si.Fscod, bsi.Bsid, bsi.Bsmod, bsi.Acmod, bsi.LfeOn, si.Frmsizecod, a.channels, a.rate)
		}
		a.push(pes[:size], 1536)
		pes = pes[size:]
	}
	return nil
}

// addEAC3 splits the PES into access units: an independent substream and
// the dependent substreams that follow it.
func (a *audioCollector) addEAC3(pts int64, pes []byte) error {
	if a.rate == 0 {
		var si eac3.SyncInfo
		if si.Unmarshal(pes) != nil {
			return nil
		}
		a.rate, a.channels = si.SampleRate(), si.ChannelCount()
	}
	a.place(a.c.unwrap(pts))
	var au []byte
	var dur uint32
	flush := func() {
		if len(au) > 0 {
			a.push(au, dur)
		}
		au = nil
	}
	for len(pes) > 0 {
		var si eac3.SyncInfo
		if si.Unmarshal(pes) != nil {
			break
		}
		size := si.FrameSize()
		if size > len(pes) {
			break
		}
		switch {
		case si.Strmtyp != 1 && si.Substreamid == 0:
			flush()
			dur = uint32(256 * si.NumBlocks())
			if a.ec3 == nil {
				a.ec3 = &ec3Params{si: si, dataRate: size * 8 * a.rate / (256 * si.NumBlocks()) / 1000, counting: true}
			} else {
				a.ec3.counting = false
			}
		case si.Strmtyp == 1 && a.ec3 != nil && a.ec3.counting:
			a.ec3.deps++
		}
		au = append(au, pes[:size]...)
		pes = pes[size:]
	}
	flush()
	if p := a.ec3; p != nil && a.stsd == nil {
		a.stsd = ec3Stsd(p.si.Fscod, p.si.Bsid, p.si.Acmod, p.si.Lfeon, p.deps, p.dataRate, a.channels, a.rate)
	}
	return nil
}

type ec3Params struct {
	si       eac3.SyncInfo
	dataRate int
	deps     int
	counting bool
}

func (a *audioCollector) track(lang string) (*Track, error) {
	n := len(a.durs)
	if n == 0 || a.stsd == nil {
		return nil, nil
	}
	f := mp4mux.Fragment{BaseDTS: a.base, Samples: make([]mp4mux.Sample, n)}
	off := 0
	for i := range n {
		f.Samples[i] = mp4mux.Sample{Size: a.sizes[i], Dur: a.durs[i], Sync: true, Off: off}
		off += int(a.sizes[i])
	}
	if a.o.Payload {
		f.Data = a.data
	}
	return &Track{
		Kind: "soun", Codec: a.codec, Language: lang, Frag: f,
		Spec: &mp4mux.TrackSpec{Handler: "soun", Timescale: uint32(a.rate), Language: lang, Stsd: a.stsd},
	}, nil
}
