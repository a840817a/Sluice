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
// included), so what a Representation holds is read from the first stored
// segments of each Period: decrypted in memory when they are AES-128
// ciphertext, then demuxed without payload.

// ticks90k converts a time in timescale units to 90 kHz ticks.
func ticks90k(v int64, timescale uint32) int64 {
	if timescale == 0 {
		return 0
	}
	ts := int64(timescale)
	return v/ts*tsdemux.ClockRate + v%ts*tsdemux.ClockRate/ts
}

// maxTSProbe bounds how many segments of one Period a probe reads.
const maxTSProbe = 8

// tsProbe is what the first segments of a TS Representation's Period say.
type tsProbe struct {
	// res is the Period's first segment.
	res *tsdemux.Result
	// track is, by role ("vide", "soun"), the first track within the probed
	// segments that carries a Spec.
	track map[string]*tsdemux.Track
	// roleErr is, by role, why that stream is unsupported.
	roleErr map[string]error
	// err is why the segments could not be read (SAMPLE-AES included).
	err error
}

// haveKey reports whether the gateway holds the AES-128 key at uri.
func (in *inspection) haveKey(uri string) bool {
	if ok, seen := in.keyOK[uri]; seen {
		return ok
	}
	_, ok := usableKey(in.v.HLSKey, uri)
	in.keyOK[uri] = ok
	return ok
}

// probeTS reads the first segments of rd inside period rp, at most
// maxTSProbe of them, until every stream the first one lists has shown its
// parameters.
func (in *inspection) probeTS(rd *repData, rp *repPeriod) *tsProbe {
	id := rd.id + "\x00" + rp.periodID
	if pr, ok := in.tsProbes[id]; ok {
		return pr
	}
	pr := &tsProbe{track: map[string]*tsdemux.Track{}, roleErr: map[string]error{}}
	in.tsProbes[id] = pr
	if len(rp.segs) == 0 {
		pr.err = errors.New("no segment is stored")
		return pr
	}
	for _, s := range rp.segs[:min(maxTSProbe, len(rp.segs))] {
		data, err := readTSSegment(in.v.read, in.v.HLSKey, TSSeg{Path: s.path, KeyURI: s.keyURI, IV: s.iv})
		if err == nil {
			var res *tsdemux.Result
			if res, err = tsdemux.Demux(data, tsdemux.Options{Video: true, Audio: true}); err == nil {
				if pr.res == nil {
					pr.res = res
				}
				err = pr.take(res)
			}
		}
		if err != nil {
			var fe *FailError
			if !errors.As(err, &fe) {
				err = fmt.Errorf("segment %d cannot be read as MPEG-TS: %w", s.no, err)
			}
			pr.err = err
			return pr
		}
		if pr.complete() {
			break
		}
	}
	return pr
}

// take records what res says about each role not yet decided. Only
// SAMPLE-AES is an error.
func (pr *tsProbe) take(res *tsdemux.Result) error {
	if _, err := tsTracks(res, nil); err != nil {
		return err // with no roles, only SAMPLE-AES fails
	}
	for _, role := range []string{"vide", "soun"} {
		if pr.track[role] != nil || pr.roleErr[role] != nil {
			continue
		}
		trs, err := tsTracks(res, []string{role})
		switch {
		case err != nil:
			pr.roleErr[role] = err
		case trs[0] != nil && trs[0].Spec != nil:
			pr.track[role] = trs[0]
		}
	}
	return nil
}

// complete reports whether every stream the first segment lists is decided.
func (pr *tsProbe) complete() bool {
	done := func(role string) bool { return pr.track[role] != nil || pr.roleErr[role] != nil }
	return (pr.res.VideoStream == nil || done("vide")) && (pr.res.AudioStream == nil || done("soun"))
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

// tsInfo describes the streams of a probed Period as an init would; nil
// when its first segment could not be read.
func tsInfo(pr *tsProbe) *initInfo {
	res := pr.res
	if res == nil {
		return nil
	}
	x := &initInfo{parsed: true, kind: "unknown"}
	audioCodec := codecName(res.AudioStream, res.AudioErr)
	if a := pr.track["soun"]; a != nil {
		audioCodec = a.Codec
	}
	switch {
	case res.VideoStream != nil:
		x.kind = "video"
		x.codec = codecName(res.VideoStream, res.VideoErr)
		if v := pr.track["vide"]; v != nil {
			x.codec = v.Codec
			x.spec = *v.Spec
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
// inside period rp (nil: none), judged from pr, rp's probe. embedded says its
// embedded audio is taken, so that must be supported too.
func (in *inspection) tsProblem(rd *repData, pr *tsProbe, embedded bool, rp *repPeriod) *Reason {
	r := func(code, detail string) *Reason {
		return &Reason{Code: code, Detail: detail, RepID: rd.id, PeriodID: rp.periodID}
	}
	// Every key the period's segments need, not only the probed ones.
	var missing []string
	for _, s := range rp.segs {
		if s.keyURI != "" && !in.haveKey(s.keyURI) && !slices.Contains(missing, hlskey.KeyID(s.keyURI)) {
			missing = append(missing, hlskey.KeyID(s.keyURI))
		}
	}
	if len(missing) > 0 {
		return r(CodeMissingKey, fmt.Sprintf("the gateway holds no AES-128 key %v (key IDs)", missing))
	}
	if pr.err != nil {
		var fe *FailError
		if errors.As(pr.err, &fe) {
			return r(fe.Code, fe.Detail)
		}
		return r(CodeUnsupportedCodec, pr.err.Error())
	}
	res := pr.res
	if res.VideoStream == nil && res.AudioStream == nil {
		return r(CodeUnsupportedCodec, "it carries no audio or video stream")
	}
	probed := min(maxTSProbe, len(rp.segs))
	none := func(what string) *Reason {
		return r(CodeUnsupportedCodec, fmt.Sprintf("none of the first %d segments of this Period carries %s", probed, what))
	}
	var fe *FailError
	if res.VideoStream != nil {
		if errors.As(pr.roleErr["vide"], &fe) {
			return r(CodeUnsupportedCodec, fe.Detail)
		}
		if pr.track["vide"] == nil {
			return none("video with SPS and PPS")
		}
	}
	if res.AudioStream != nil && (res.VideoStream == nil || embedded) {
		if errors.As(pr.roleErr["soun"], &fe) {
			if res.VideoStream == nil {
				return r(CodeUnsupportedCodec, fe.Detail)
			}
			return r(CodeUnsupportedCodec, "its embedded audio: "+fe.Detail+" (choose a separate audio Representation to replace it)")
		}
		if pr.track["soun"] == nil {
			return none("audio samples")
		}
	}
	return nil
}
