package export

import (
	"errors"
	"fmt"
	"slices"

	"github.com/a840817a/sluice/internal/hlskey"
	"github.com/a840817a/sluice/internal/mp4mux"
	"github.com/a840817a/sluice/internal/tsdemux"
)

// The MPEG-TS half of Inspect. A TS segment has no init, and the index's
// media type is unreliable (every HLS Representation is "video", audio-only ones
// included), so what a Representation holds is read from its first stored
// segment: decrypted in memory when it is AES-128 ciphertext, then demuxed
// without payload.

// ticks90k converts a time in timescale units to 90 kHz ticks.
func ticks90k(v int64, timescale uint32) int64 {
	if timescale == 0 {
		return 0
	}
	ts := int64(timescale)
	return v/ts*tsdemux.ClockRate + v%ts*tsdemux.ClockRate/ts
}

// tsSniff is what the first stored segment of a TS Representation says.
type tsSniff struct {
	res *tsdemux.Result
	err error
	// info describes the streams the way an fMP4 init would; nil when the
	// segment could not be read.
	info *initInfo
	// missingKey is the URI of an AES-128 key the gateway does not hold.
	missingKey string
	encrypted  bool
}

// haveKey reports whether the gateway holds the AES-128 key at uri.
func (in *inspection) haveKey(uri string) bool {
	if ok, seen := in.keyOK[uri]; seen {
		return ok
	}
	ok := false
	if in.v.HLSKey != nil {
		k, err := in.v.HLSKey(uri)
		ok = err == nil && len(k) == hlskey.KeyLength
	}
	in.keyOK[uri] = ok
	return ok
}

func (in *inspection) sniff(rd *repData) *tsSniff {
	if s, ok := in.sniffs[rd.id]; ok {
		return s
	}
	s := &tsSniff{}
	in.sniffs[rd.id] = s
	var first *segment
	for _, rp := range rd.periods {
		for i := range rp.segs {
			if rp.segs[i].keyURI != "" {
				s.encrypted = true
			}
			if first == nil {
				first = &rp.segs[i]
			}
		}
	}
	if first == nil {
		s.err = errors.New("no segment is stored")
		return s
	}
	data, err := in.v.read(first.path)
	if err != nil {
		s.err = err
		return s
	}
	if first.keyURI != "" {
		var key []byte
		if in.haveKey(first.keyURI) {
			key, _ = in.v.HLSKey(first.keyURI)
		}
		if key == nil {
			s.missingKey = first.keyURI
			return s
		}
		if data, err = hlskey.Decrypt(data, key, first.iv); err != nil {
			s.err = fmt.Errorf("decrypting: %w", err)
			return s
		}
	}
	res, err := tsdemux.Demux(data, tsdemux.Options{Video: true, Audio: true})
	if err != nil {
		s.err = err
		return s
	}
	s.res = res
	s.info = tsInfo(res)
	if res.Audio == nil && res.AudioErr != nil {
		in.brokenAudio[rd.id] = true
	}
	return s
}

// codecName is the codec to show for a stream of res.
func codecName(st *tsdemux.Stream, err error) string {
	var ue *tsdemux.UnsupportedError
	if errors.As(err, &ue) {
		return ue.Name
	}
	if st != nil {
		return st.Codec
	}
	return ""
}

// tsInfo describes the streams of a sniffed segment as an init would.
func tsInfo(res *tsdemux.Result) *initInfo {
	x := &initInfo{parsed: true, kind: "unknown"}
	audioCodec := codecName(res.AudioStream, res.AudioErr)
	if res.Audio != nil {
		audioCodec = res.Audio.Codec
	}
	switch {
	case res.VideoStream != nil:
		x.kind = "video"
		x.codec = codecName(res.VideoStream, res.VideoErr)
		if res.Video != nil {
			x.codec = res.Video.Codec
			if res.Video.Spec != nil {
				x.spec = *res.Video.Spec
			}
		}
		if res.AudioStream != nil {
			x.audio = &embeddedAudio{codec: audioCodec, language: res.AudioStream.Language}
		}
	case res.AudioStream != nil:
		x.kind = "audio"
		x.codec = audioCodec
		x.spec = mp4mux.TrackSpec{Language: res.AudioStream.Language}
	}
	return x
}

// tsProblem is the first reason the TS Representation cannot be exported
// inside period rp (nil: none). embedded says its embedded audio is taken,
// so that must be supported too.
func (in *inspection) tsProblem(rd *repData, sn *tsSniff, embedded bool, rp *repPeriod) *Reason {
	r := func(code, detail string) *Reason {
		return &Reason{Code: code, Detail: detail, RepID: rd.id, PeriodID: rp.periodID}
	}
	// Every key the period's segments need, not only the first segment's.
	var missing []string
	for _, s := range rp.segs {
		if s.keyURI != "" && !in.haveKey(s.keyURI) && !slices.Contains(missing, hlskey.KeyID(s.keyURI)) {
			missing = append(missing, hlskey.KeyID(s.keyURI))
		}
	}
	if len(missing) > 0 {
		return r(CodeMissingKey, fmt.Sprintf("the gateway holds no AES-128 key %v (key IDs)", missing))
	}
	if sn.missingKey != "" {
		return r(CodeMissingKey, "the gateway holds no AES-128 key "+hlskey.KeyID(sn.missingKey))
	}
	if sn.err != nil {
		return r(CodeUnsupportedCodec, "its first segment cannot be read as MPEG-TS: "+sn.err.Error())
	}
	res := sn.res
	switch {
	case res.SampleAES:
		return r(CodeTSSampleAES, "its streams are SAMPLE-AES encrypted, which this gateway does not decrypt")
	case res.VideoStream == nil && res.AudioStream == nil:
		return r(CodeUnsupportedCodec, "it carries no audio or video stream")
	}
	var ue *tsdemux.UnsupportedError
	switch {
	case res.VideoStream != nil && errors.As(res.VideoErr, &ue):
		return r(CodeUnsupportedCodec, ue.Error())
	case res.VideoStream == nil && errors.As(res.AudioErr, &ue):
		return r(CodeUnsupportedCodec, ue.Error())
	case res.VideoStream != nil && res.Video == nil:
		return r(CodeUnsupportedCodec, "its first segment carries no video samples")
	case res.VideoStream != nil && res.Video.Spec == nil:
		return r(CodeUnsupportedCodec, "its first segment carries no SPS and PPS")
	case res.VideoStream == nil && res.Audio == nil:
		return r(CodeUnsupportedCodec, "its first segment carries no audio samples")
	}
	if embedded && res.AudioStream != nil {
		if errors.As(res.AudioErr, &ue) {
			return r(CodeUnsupportedCodec, "its embedded audio: "+ue.Error()+" (choose a separate audio Representation to replace it)")
		}
		if res.Audio == nil {
			return r(CodeUnsupportedCodec, "its first segment carries no audio samples")
		}
	}
	return nil
}
