package export

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/a840817a/sluice/internal/mp4mux/mp4muxtest"
	"github.com/a840817a/sluice/internal/store"
)

const tsFixtures = "../../testdata/ts"

// tsFix is a run of MPEG-TS segments of the fixtures.
type tsFix struct {
	dir, pattern string
	n            int
}

func (f tsFix) seg(t testing.TB, i int) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(tsFixtures, f.dir, fmt.Sprintf(f.pattern, i)))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// tsOpts says how seedTS stores a run.
type tsOpts struct {
	first uint64 // number of the first segment (default 1)
	// disc lists indexes (into the run) of segments that begin a discontinuity.
	disc []int
	// keyURI and iv make the run look like stored AES-128 ciphertext.
	keyURI string
	iv     []byte
	// edit replaces the bytes of segment i before it is stored.
	edit func(i int, b []byte) []byte
}

// seedTS stores run f as representation r of channel/period and returns the
// segment number after the last. The sidecar says 0.5 s per segment, as the
// playlists of the fixtures do.
func seedTS(t testing.TB, dataDir, channel, period string, r fixRep, f tsFix, o tsOpts) uint64 {
	t.Helper()
	l := loc(dataDir, channel, period, r)
	if err := os.MkdirAll(l.Dir(), 0o755); err != nil {
		t.Fatal(err)
	}
	no := o.first
	if no == 0 {
		no = 1
	}
	for i := range f.n {
		b := f.seg(t, i)
		if o.edit != nil {
			b = o.edit(i, b)
		}
		if err := os.WriteFile(l.SegmentPath(no, store.ExtTS), b, 0o644); err != nil {
			t.Fatal(err)
		}
		m := store.SegmentMeta{SegNo: no, StartPTS: int64(no) * 45000, EndPTS: int64(no+1) * 45000, Timescale: 90000}
		for _, d := range o.disc {
			if d == i {
				m.Discontinuity = true
			}
		}
		if o.keyURI != "" {
			m.KeyURI, m.IV = o.keyURI, o.iv
		}
		if err := l.AppendRecord(m); err != nil {
			t.Fatal(err)
		}
		no++
	}
	return no
}

// tsView is the VOD view of the channel for an HLS source.
func tsView(t testing.TB, dataDir string) View {
	v := vodView(t.(*testing.T), dataDir, "c")
	v.IsHLS = true
	return v
}

var (
	tsMuxedRep  = fixRep{"t", "video", "0", "video/t"}
	tsVideoRep  = fixRep{"v", "video", "0", "video/v"}
	tsAudioRep  = fixRep{"a", "audio", "1", "audio/a"}
	tsAudioRep2 = fixRep{"b", "audio", "1", "audio/b"}
)

// --- the reference ---

func loadRef(t testing.TB, dir string) *mp4muxtest.File {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(tsFixtures, dir, "ref.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	f, err := mp4muxtest.Read(b)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func tracksOf(f *mp4muxtest.File, handler string) []*mp4muxtest.Track {
	var out []*mp4muxtest.Track
	for _, tr := range f.Tracks {
		if tr.Handler == handler {
			out = append(out, tr)
		}
	}
	return out
}

// normAU drops the parameter sets and delimiters of a length-prefixed access
// unit (H.264 types 7, 8, 9; H.265 types 32..35), which the reference and the
// export keep in different places, and joins the rest.
func normAU(au []byte, hevc bool) []byte {
	var out []byte
	for len(au) >= 4 {
		n := int(binary.BigEndian.Uint32(au))
		nal := au[4 : 4+n]
		au = au[4+n:]
		typ := int(nal[0] & 0x1F)
		drop := typ == 7 || typ == 8 || typ == 9
		if hevc {
			typ = int(nal[0] >> 1 & 0x3F)
			drop = typ >= 32 && typ <= 35
		}
		if !drop {
			out = append(append(out, nal...), 0xFF, 0xFE)
		}
	}
	return out
}

func hasParamNAL(au []byte, hevc bool) bool {
	for len(au) >= 4 {
		n := int(binary.BigEndian.Uint32(au))
		nal := au[4 : 4+n]
		au = au[4+n:]
		typ := int(nal[0] & 0x1F)
		if hevc {
			typ = int(nal[0] >> 1 & 0x3F)
			if typ >= 32 && typ <= 35 {
				return true
			}
		} else if typ == 7 || typ == 8 || typ == 9 {
			return true
		}
	}
	return false
}

// sameAsRef compares the samples of got with the reference's: access units
// byte for byte (after normAU for video) and presentation time differences.
func sameAsRef(t testing.TB, got, ref *mp4muxtest.Track, hevc bool) {
	t.Helper()
	if len(got.Samples) != len(ref.Samples) {
		t.Fatalf("%s: %d samples, reference %d", got.Handler, len(got.Samples), len(ref.Samples))
	}
	tol := 1.5 / float64(got.Timescale)
	if got.Handler == "vide" {
		tol = 1.0 / 90000
	}
	for i := range got.Samples {
		a, b := got.Samples[i].Data, ref.Samples[i].Data
		if got.Handler == "vide" {
			a, b = normAU(a, hevc), normAU(b, hevc)
		}
		if !bytes.Equal(a, b) {
			t.Fatalf("%s sample %d differs (%d bytes, reference %d)", got.Handler, i, len(a), len(b))
		}
		if d := (got.PTS(i) - got.PTS(0)) - (ref.PTS(i) - ref.PTS(0)); math.Abs(d) > tol {
			t.Fatalf("%s sample %d: pts differs from the reference by %v", got.Handler, i, d)
		}
		if got.Samples[i].Sync != ref.Samples[i].Sync {
			t.Fatalf("%s sample %d: sync = %v, reference %v", got.Handler, i, got.Samples[i].Sync, ref.Samples[i].Sync)
		}
	}
}

func ffmpegBin(t testing.TB) string {
	t.Helper()
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		return p
	}
	if _, err := os.Stat("/opt/homebrew/bin/ffmpeg"); err == nil {
		return "/opt/homebrew/bin/ffmpeg"
	}
	t.Skip("ffmpeg is not installed")
	return ""
}

// decodes fails the test when ffmpeg complains about the file.
func decodes(t testing.TB, data []byte) {
	t.Helper()
	bin := ffmpegBin(t)
	p := filepath.Join(t.TempDir(), "x.mp4")
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(bin, "-v", "error", "-i", p, "-f", "null", "-").CombinedOutput()
	if err != nil || len(bytes.TrimSpace(out)) != 0 {
		t.Fatalf("ffmpeg: %v\n%s", err, out)
	}
}

// --- tests ---

func TestExportMPEGTSMatchesReference(t *testing.T) {
	for _, c := range []struct {
		dir    string
		hevc   bool
		vcodec string
		acodec string
	}{
		{"h264_aac", false, "avc1", "mp4a"},
		{"hevc_aac", true, "hvc1", "mp4a"},
		{"h264_mp3", false, "avc1", "mp4a"},
		{"h264_ac3", false, "avc1", "ac-3"},
		{"h264_eac3", false, "avc1", "ec-3"},
		{"wrap", false, "avc1", "mp4a"},
	} {
		t.Run(c.dir, func(t *testing.T) {
			dir := t.TempDir()
			seedTS(t, dir, "c", "p", tsMuxedRep, tsFix{c.dir, "seg-%d.ts", 4}, tsOpts{})
			v := tsView(t, dir)
			p := Inspect(v, Selection{})
			if !p.Eligible {
				t.Fatalf("reasons = %v %v", codes(p.Reasons), p.Reasons)
			}
			var size int64
			for i := range 4 {
				size += int64(len((tsFix{c.dir, "seg-%d.ts", 4}).seg(t, i)))
			}
			if p.EstimatedBytes != size {
				t.Fatalf("estimated %d bytes, the segments are %d", p.EstimatedBytes, size)
			}
			if o := p.Options[0]; !o.Muxed || o.Kind != "video" || o.Format != "ts" || o.Codec != c.vcodec || o.Width != 160 || o.Height != 90 {
				t.Fatalf("option = %+v", o)
			}
			if len(p.Included) != 2 || !p.Included[1].Embedded {
				t.Fatalf("included = %+v", p.Included)
			}
			f, data := exportOK(t, dir, v, Selection{})
			ref := loadRef(t, c.dir)
			sameAsRef(t, tracksOf(f, "vide")[0], tracksOf(ref, "vide")[0], c.hevc)
			sameAsRef(t, tracksOf(f, "soun")[0], tracksOf(ref, "soun")[0], false)
			// The parameter sets live in the sample entry (avc1/hvc1), not in the samples.
			for i, s := range tracksOf(f, "vide")[0].Samples {
				if hasParamNAL(s.Data, c.hevc) {
					t.Fatalf("video sample %d carries an SPS, PPS or delimiter", i)
				}
			}
			if len(f.Tracks) != 2 {
				t.Fatalf("%d tracks", len(f.Tracks))
			}
			decodes(t, data)
			// ffmpeg's view of the sample entries.
			for _, want := range []string{c.vcodec, c.acodec} {
				if want == "mp4a" && c.acodec == "mp4a" && !bytes.Contains(data, []byte("esds")) {
					t.Errorf("no esds")
				}
				if !bytes.Contains(data, []byte(want)) {
					t.Errorf("no %q sample entry", want)
				}
			}
		})
	}
}

func TestExportMPEGTSDemuxedRenditions(t *testing.T) {
	dir := t.TempDir()
	seedTS(t, dir, "c", "p", tsVideoRep, tsFix{"demuxed", "video-%d.ts", 4}, tsOpts{})
	seedTS(t, dir, "c", "p", tsAudioRep, tsFix{"demuxed", "audio-%d.ts", 5}, tsOpts{})
	v := tsView(t, dir)
	p := Inspect(v, sel("v", "a"))
	if !p.Eligible {
		t.Fatalf("reasons = %v", p.Reasons)
	}
	kinds := map[string]string{}
	for _, o := range p.Options {
		kinds[o.RepID] = o.Kind
		if o.Muxed {
			t.Errorf("%s is not muxed", o.RepID)
		}
	}
	if kinds["v"] != "video" || kinds["a"] != "audio" {
		t.Fatalf("kinds = %v", kinds)
	}
	f, data := exportOK(t, dir, v, sel("v", "a"))
	ref := loadRef(t, "h264_aac") // the same streams, muxed
	sameAsRef(t, tracksOf(f, "vide")[0], tracksOf(ref, "vide")[0], false)
	sameAsRef(t, tracksOf(f, "soun")[0], tracksOf(ref, "soun")[0], false)
	decodes(t, data)
}

// An audio-only Representation is a "video" Representation to the index; the
// stream decides.
func TestExportMPEGTSAudioOnlyVariantIsAudio(t *testing.T) {
	dir := t.TempDir()
	seedTS(t, dir, "c", "p", tsMuxedRep, tsFix{"h264_aac", "seg-%d.ts", 4}, tsOpts{})
	seedTS(t, dir, "c", "p", fixRep{"w", "video", "0", "video/w"}, tsFix{"demuxed", "audio-%d.ts", 5}, tsOpts{})
	v := tsView(t, dir)
	p := Inspect(v, sel("t", "w"))
	if !p.Eligible {
		t.Fatalf("reasons = %v", p.Reasons)
	}
	for _, o := range p.Options {
		if o.RepID == "w" && o.Kind != "audio" {
			t.Fatalf("w is %q", o.Kind)
		}
	}
	if d := p.Default; d.VideoRep != "t" {
		t.Fatalf("default = %+v", d)
	}
	if Inspect(v, sel("w")).Eligible {
		t.Fatal("an audio-only Representation must not be offered as video")
	}
	f, _ := exportOK(t, dir, v, sel("t", "w"))
	// The audio of the muxed Representation is replaced by the separate one.
	sameAsRef(t, tracksOf(f, "soun")[0], tracksOf(loadRef(t, "h264_aac"), "soun")[0], false)
	if n := len(tracksOf(f, "soun")); n != 1 {
		t.Fatalf("%d audio tracks", n)
	}
}

func TestExportMPEGTSTakesTheFirstEmbeddedAudio(t *testing.T) {
	dir := t.TempDir()
	seedTS(t, dir, "c", "p", tsMuxedRep, tsFix{"two_audio", "seg-%d.ts", 4}, tsOpts{})
	v := tsView(t, dir)
	f, data := exportOK(t, dir, v, Selection{})
	ref := loadRef(t, "two_audio")
	if len(tracksOf(ref, "soun")) != 2 || len(f.Tracks) != 2 {
		t.Fatalf("reference has %d audio tracks, export %d tracks", len(tracksOf(ref, "soun")), len(f.Tracks))
	}
	got, first := tracksOf(f, "soun")[0], tracksOf(ref, "soun")[0]
	sameAsRef(t, got, first, false)
	if bytes.Equal(got.Samples[0].Data, tracksOf(ref, "soun")[1].Samples[0].Data) {
		t.Fatal("the second audio stream was taken")
	}
	if lang := []byte(got.Language); len(lang) != 3 || string([]byte{lang[0] + 0x60, lang[1] + 0x60, lang[2] + 0x60}) != "eng" {
		t.Errorf("language = %q", got.Language)
	}
	decodes(t, data)
}

func TestMPEGTSRefusals(t *testing.T) {
	for _, c := range []struct {
		name, dir, want, detail string
	}{
		{"mpeg2video", "mpeg2", CodeUnsupportedCodec, "mpeg2video"},
		{"sample-aes", "sample_aes", CodeTSSampleAES, "SAMPLE-AES"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			n := 2
			if c.dir == "mpeg2" {
				n = 4
			}
			seedTS(t, dir, "c", "p", tsMuxedRep, tsFix{c.dir, "seg-%d.ts", n}, tsOpts{})
			p := Inspect(tsView(t, dir), sel("t"))
			if p.Eligible || !hasCode(p.Reasons, c.want) {
				t.Fatalf("reasons = %v", p.Reasons)
			}
			for _, r := range p.Reasons {
				if r.Code == c.want && !strings.Contains(r.Detail, c.detail) {
					t.Errorf("detail = %q", r.Detail)
				}
			}
			if o := p.Options[0]; o.Selectable || o.Problem == nil || o.Problem.Code != c.want {
				t.Fatalf("option = %+v", o)
			}
			if _, err := p.Tracks(); err == nil {
				t.Fatal("ineligible preflights build no tracks")
			}
		})
	}
}

// An unsupported embedded audio stops the video unless a separate audio
// Representation replaces it.
func TestMPEGTSUnsupportedEmbeddedAudioCanBeReplaced(t *testing.T) {
	dir := t.TempDir()
	// Turn the AAC stream (type 0x0f) of every segment into DTS (0x82).
	retype := func(_ int, b []byte) []byte { return retypeStream(t, b, 0x0F, 0x82) }
	seedTS(t, dir, "c", "p", tsMuxedRep, tsFix{"h264_aac", "seg-%d.ts", 4}, tsOpts{edit: retype})
	seedTS(t, dir, "c", "p", tsAudioRep, tsFix{"demuxed", "audio-%d.ts", 5}, tsOpts{})
	v := tsView(t, dir)
	p := Inspect(v, Selection{})
	if p.Default.VideoRep != "t" || len(p.Default.AudioReps) != 1 || p.Default.AudioReps[0] != "a" {
		t.Fatalf("default = %+v", p.Default)
	}
	if !p.Eligible {
		t.Fatalf("reasons = %v", p.Reasons)
	}
	if q := Inspect(v, sel("t")); q.Eligible || !hasCode(q.Reasons, CodeUnsupportedCodec) || !strings.Contains(q.Reasons[0].Detail, "dts") {
		t.Fatalf("reasons = %v", q.Reasons)
	}
	f, _ := exportOK(t, dir, v, Selection{})
	sameAsRef(t, tracksOf(f, "soun")[0], tracksOf(loadRef(t, "h264_aac"), "soun")[0], false)
}

// retypeStream rewrites the stream type of the PMT entries of type from, and
// the CRC.
func retypeStream(t testing.TB, b []byte, from, to byte) []byte {
	t.Helper()
	b = append([]byte(nil), b...)
	for off := 0; off+188 <= len(b); off += 188 {
		p := b[off : off+188]
		pid := int(p[1]&0x1F)<<8 | int(p[2])
		if pid != 0x1000 || p[1]&0x40 == 0 {
			continue
		}
		sec := p[5:]
		length := int(sec[1]&0x0F)<<8 | int(sec[2])
		end := 3 + length
		pil := int(sec[10]&0x0F)<<8 | int(sec[11])
		for j := 12 + pil; j < end-4; {
			if sec[j] == from {
				sec[j] = to
			}
			j += 5 + (int(sec[j+3]&0x0F)<<8 | int(sec[j+4]))
		}
		crc := uint32(0xFFFFFFFF)
		for _, x := range sec[:end-4] {
			crc ^= uint32(x) << 24
			for range 8 {
				if crc&0x80000000 != 0 {
					crc = crc<<1 ^ 0x04C11DB7
				} else {
					crc <<= 1
				}
			}
		}
		binary.BigEndian.PutUint32(sec[end-4:], crc)
	}
	return b
}

// nullPID turns every packet of pid into a null packet.
func nullPID(b []byte, pid int) []byte {
	b = append([]byte(nil), b...)
	for off := 0; off+188 <= len(b); off += 188 {
		p := b[off : off+188]
		if int(p[1]&0x1F)<<8|int(p[2]) == pid {
			p[1], p[2], p[3] = 0x1F, 0xFF, 0x10
		}
	}
	return b
}

// A declared stream with no packet in a segment must not stop the export; the
// audio simply has a hole there.
func TestExportMPEGTSSegmentWithoutAudio(t *testing.T) {
	dir := t.TempDir()
	drop := func(i int, b []byte) []byte {
		if i == 2 {
			return nullPID(b, 0x101)
		}
		return b
	}
	seedTS(t, dir, "c", "p", tsMuxedRep, tsFix{"h264_aac", "seg-%d.ts", 4}, tsOpts{edit: drop})
	v := tsView(t, dir)
	f, data := exportOK(t, dir, v, Selection{})
	ref := loadRef(t, "h264_aac")
	sameAsRef(t, tracksOf(f, "vide")[0], tracksOf(ref, "vide")[0], false)
	a, ra := tracksOf(f, "soun")[0], tracksOf(ref, "soun")[0]
	if len(a.Samples) >= len(ra.Samples) || len(a.Samples) < len(ra.Samples)/2 {
		t.Fatalf("%d audio samples, reference %d", len(a.Samples), len(ra.Samples))
	}
	// The samples that remain keep their places in time.
	last := len(a.Samples) - 1
	if d := (a.PTS(last) - a.PTS(0)) - (ra.PTS(len(ra.Samples)-1) - ra.PTS(0)); math.Abs(d) > 0.1 {
		t.Errorf("audio ends %v s away from the reference", d)
	}
	decodes(t, data)
}

// The same when the first segment is the one without audio: the preflight
// looks past it for the stream.
func TestExportMPEGTSFirstSegmentWithoutAudio(t *testing.T) {
	dir := t.TempDir()
	drop := func(i int, b []byte) []byte {
		if i == 0 {
			return nullPID(b, 0x101)
		}
		return b
	}
	seedTS(t, dir, "c", "p", tsMuxedRep, tsFix{"h264_aac", "seg-%d.ts", 4}, tsOpts{edit: drop})
	v := tsView(t, dir)
	if p := Inspect(v, Selection{}); !p.Eligible {
		t.Fatalf("reasons = %v", p.Reasons)
	}
	f, data := exportOK(t, dir, v, Selection{})
	a, ra := tracksOf(f, "soun")[0], tracksOf(loadRef(t, "h264_aac"), "soun")[0]
	if len(a.Samples) >= len(ra.Samples) {
		t.Fatalf("%d audio samples, reference %d", len(a.Samples), len(ra.Samples))
	}
	decodes(t, data)
}

// Embedded audio that no probed segment carries is refused in the preflight.
func TestMPEGTSEmbeddedAudioAbsentFromEveryProbedSegmentIsRefused(t *testing.T) {
	dir := t.TempDir()
	drop := func(_ int, b []byte) []byte { return nullPID(b, 0x101) }
	seedTS(t, dir, "c", "p", tsMuxedRep, tsFix{"h264_aac", "seg-%d.ts", 4}, tsOpts{edit: drop})
	p := Inspect(tsView(t, dir), sel("t"))
	if p.Eligible || !hasCode(p.Reasons, CodeUnsupportedCodec) {
		t.Fatalf("reasons = %v", p.Reasons)
	}
	for _, r := range p.Reasons {
		if r.Code == CodeUnsupportedCodec && !strings.Contains(r.Detail, "none of the first 4 segments") {
			t.Errorf("detail = %q", r.Detail)
		}
	}
}

func TestExportMPEGTSDiscontinuity(t *testing.T) {
	dir := t.TempDir()
	next := seedTS(t, dir, "c", "p", tsMuxedRep, tsFix{"h264_aac", "seg-%d.ts", 4}, tsOpts{})
	seedTS(t, dir, "c", "p", tsMuxedRep, tsFix{"disc_b", "seg-%d.ts", 4}, tsOpts{first: next, disc: []int{0}})
	v := tsView(t, dir)
	f, data := exportOK(t, dir, v, Selection{})
	ra, rb := loadRef(t, "h264_aac"), loadRef(t, "disc_b")
	got := tracksOf(f, "vide")[0]
	va, vb := tracksOf(ra, "vide")[0], tracksOf(rb, "vide")[0]
	if len(got.Samples) != len(va.Samples)+len(vb.Samples) {
		t.Fatalf("%d samples, want %d + %d", len(got.Samples), len(va.Samples), len(vb.Samples))
	}
	for i, s := range got.Samples {
		want := va.Samples
		j := i
		if i >= len(va.Samples) {
			want, j = vb.Samples, i-len(va.Samples)
		}
		if !bytes.Equal(normAU(s.Data, false), normAU(want[j].Data, false)) {
			t.Fatalf("video sample %d differs", i)
		}
	}
	// The second clip follows the first without a hole or an overlap.
	end := got.PTS(len(va.Samples)-1) + 1.0/24
	if d := got.PTS(len(va.Samples)) - got.PTS(0) - (end - got.PTS(0)); math.Abs(d) > 0.1 {
		t.Errorf("second clip starts %v s off the end of the first", d)
	}
	for i := 1; i < len(got.Samples); i++ {
		if got.Samples[i].DTS <= got.Samples[i-1].DTS {
			t.Fatalf("decode time does not advance at %d", i)
		}
	}
	// Audio follows the same seam.
	aud := tracksOf(f, "soun")[0]
	if n := len(tracksOf(ra, "soun")[0].Samples) + len(tracksOf(rb, "soun")[0].Samples); len(aud.Samples) != n {
		t.Fatalf("%d audio samples, want %d", len(aud.Samples), n)
	}
	decodes(t, data)

	// One track with a seam and one without cannot be aligned.
	dir = t.TempDir()
	n2 := seedTS(t, dir, "c", "p", tsVideoRep, tsFix{"demuxed", "video-%d.ts", 4}, tsOpts{disc: []int{2}})
	_ = n2
	seedTS(t, dir, "c", "p", tsAudioRep, tsFix{"demuxed", "audio-%d.ts", 5}, tsOpts{})
	if p := Inspect(tsView(t, dir), sel("v", "a")); p.Eligible || !hasCode(p.Reasons, CodeDiscontinuityMismatch) {
		t.Fatalf("reasons = %v", p.Reasons)
	}
}

var aesKey = []byte("KKKKKKKKKKKKKKKK")

const aesURI = "http://origin.test/key"

func aesIV() []byte {
	iv, _ := hex.DecodeString("00112233445566778899aabbccddeeff")
	return iv
}

func TestExportMPEGTSAES128(t *testing.T) {
	dir := t.TempDir()
	seedTS(t, dir, "c", "p", tsMuxedRep, tsFix{"aes128", "seg-%d.ts", 4}, tsOpts{keyURI: aesURI, iv: aesIV()})
	var asked []string
	v := tsView(t, dir)
	v.HLSKey = func(uri string) ([]byte, error) {
		asked = append(asked, uri)
		if uri != aesURI {
			return nil, fmt.Errorf("no key %s", uri)
		}
		return aesKey, nil
	}
	before := hashTree(t, dir)
	p := Inspect(v, Selection{})
	if !p.Eligible || !p.Options[0].Encrypted {
		t.Fatalf("reasons = %v, option = %+v", p.Reasons, p.Options[0])
	}
	f, data := exportOK(t, dir, v, Selection{})
	if after := hashTree(t, dir); after != before {
		t.Fatal("the stored files changed")
	}
	if len(asked) == 0 {
		t.Fatal("the key was never asked for")
	}
	// The same samples the clear twin gives.
	clear := loadRef(t, "aes128_clear")
	sameAsRef(t, tracksOf(f, "vide")[0], tracksOf(clear, "vide")[0], false)
	sameAsRef(t, tracksOf(f, "soun")[0], tracksOf(clear, "soun")[0], false)
	dir2 := t.TempDir()
	seedTS(t, dir2, "c", "p", tsMuxedRep, tsFix{"aes128_clear", "seg-%d.ts", 4}, tsOpts{})
	f2, _ := exportOK(t, dir2, tsView(t, dir2), Selection{})
	for i, tr := range f.Tracks {
		if len(tr.Samples) != len(f2.Tracks[i].Samples) {
			t.Fatalf("track %d: %d samples, clear twin %d", i, len(tr.Samples), len(f2.Tracks[i].Samples))
		}
		for j := range tr.Samples {
			if !bytes.Equal(tr.Samples[j].Data, f2.Tracks[i].Samples[j].Data) {
				t.Fatalf("track %d sample %d differs from the clear twin's", i, j)
			}
		}
	}
	decodes(t, data)
}

func TestMPEGTSAES128MissingKey(t *testing.T) {
	dir := t.TempDir()
	seedTS(t, dir, "c", "p", tsMuxedRep, tsFix{"aes128", "seg-%d.ts", 4}, tsOpts{keyURI: aesURI, iv: aesIV()})
	// A second key that only a later segment uses.
	l := loc(dir, "c", "p", tsMuxedRep)
	if err := l.AppendRecord(store.SegmentMeta{SegNo: 4, StartPTS: 4 * 45000, EndPTS: 5 * 45000, Timescale: 90000,
		KeyURI: "http://origin.test/key2", IV: aesIV()}); err != nil {
		t.Fatal(err)
	}
	for name, hls := range map[string]func(string) ([]byte, error){
		"no store": nil,
		"only key1": func(u string) ([]byte, error) {
			return aesKey, map[bool]error{true: nil, false: os.ErrNotExist}[u == aesURI]
		},
	} {
		t.Run(name, func(t *testing.T) {
			v := tsView(t, dir)
			v.HLSKey = hls
			p := Inspect(v, sel("t"))
			if p.Eligible || !hasCode(p.Reasons, CodeMissingKey) {
				t.Fatalf("reasons = %v", p.Reasons)
			}
			if p.Options[0].Selectable {
				t.Fatal("the option must say its key is missing")
			}
			for _, r := range p.Reasons {
				if strings.Contains(r.Detail, "origin.test") {
					t.Errorf("the key URI leaked into %q", r.Detail)
				}
			}
		})
	}
}

// A key that does not decrypt the segments fails the job rather than
// writing a broken file.
func TestExportMPEGTSAES128WrongKeyFails(t *testing.T) {
	dir := t.TempDir()
	seedTS(t, dir, "c", "p", tsMuxedRep, tsFix{"aes128", "seg-%d.ts", 4}, tsOpts{keyURI: aesURI, iv: aesIV()})
	v := tsView(t, dir)
	v.HLSKey = func(string) ([]byte, error) { return []byte("0123456789abcdef"), nil }
	p := Inspect(v, sel("t"))
	if p.Eligible {
		t.Fatal("a wrong key must not pass the preflight, which decrypts the first segment")
	}
	if !hasCode(p.Reasons, CodeUnsupportedCodec) {
		t.Fatalf("reasons = %v", p.Reasons)
	}
}

// A segment of another codec in the middle of a run is refused with a code.
func TestExportMPEGTSCodecChangeFailsTheJob(t *testing.T) {
	dir := t.TempDir()
	hevc := tsFix{"hevc_aac", "seg-%d.ts", 4}
	swap := func(i int, b []byte) []byte {
		if i == 2 {
			return hevc.seg(t, 2)
		}
		return b
	}
	seedTS(t, dir, "c", "p", tsMuxedRep, tsFix{"h264_aac", "seg-%d.ts", 4}, tsOpts{edit: swap})
	// The preflight only looks at the start of each Period, so it cannot see the change.
	if p := Inspect(tsView(t, dir), Selection{}); !p.Eligible {
		t.Fatalf("preflight refused a change it cannot see: %v", p.Reasons)
	}
	j, _ := runExport(t, dir, tsView(t, dir), Selection{})
	if j.State != StateFailed || j.Error == nil || j.Error.Code != "codec_params_differ" {
		t.Fatalf("job = %+v %+v", j, j.Error)
	}
	// It fails while indexing, before any of the file is written.
	files, _ := filepath.Glob(filepath.Join(store.ChannelDir(dir, "c"), "exports", "*.mp4*"))
	if len(files) != 0 {
		t.Fatalf("a failed job left %v", files)
	}
}

// A codec that changes from one Period to the next is seen by the preflight,
// which probes the start of every Period.
func TestMPEGTSCodecChangeBetweenPeriodsIsRefusedInPreflight(t *testing.T) {
	dir := t.TempDir()
	seedTS(t, dir, "c", "p", tsMuxedRep, tsFix{"h264_aac", "seg-%d.ts", 4}, tsOpts{})
	seedTS(t, dir, "c", "q", tsMuxedRep, tsFix{"hevc_aac", "seg-%d.ts", 4}, tsOpts{})
	v := tsView(t, dir)
	v.DocOrder = []string{"p", "q"}
	p := Inspect(v, sel("t"))
	if p.Eligible || !hasCode(p.Reasons, CodeCodecParamsDiffer) {
		t.Fatalf("reasons = %v", p.Reasons)
	}
	for _, r := range p.Reasons {
		if r.Code == CodeCodecParamsDiffer && (r.PeriodID != "q" || !strings.Contains(r.Detail, "video")) {
			t.Errorf("reason = %+v; the video changes in q, the audio does not", r)
		}
	}
}

func TestMPEGTSSegmentsWithoutSidecarAreHoles(t *testing.T) {
	dir := t.TempDir()
	seedTS(t, dir, "c", "p", tsMuxedRep, tsFix{"h264_aac", "seg-%d.ts", 4}, tsOpts{})
	l := loc(dir, "c", "p", tsMuxedRep)
	// A file the index never heard of, between two known ones.
	if err := os.Remove(l.SegmentPath(3, store.ExtTS)); err != nil {
		t.Fatal(err)
	}
	copyFile(t, filepath.Join(tsFixtures, "h264_aac", "seg-2.ts"), l.SegmentPath(3, store.ExtTS))
	// The sidecar record of 3 goes: the rebuild skips the file.
	side, _ := l.Records()
	os.Remove(l.SidecarPath())
	for _, m := range side {
		if m.SegNo != 3 {
			_ = l.AppendRecord(m)
		}
	}
	p := Inspect(tsView(t, dir), Selection{})
	if len(p.Holes) != 1 || p.Holes[0].Count != 1 || p.Holes[0].Ranges[0].From != 3 {
		t.Fatalf("holes = %+v, reasons = %v", p.Holes, p.Reasons)
	}
}

// A segment's 33-bit timestamps are placed on the wrap the playlist says it
// is on, so a run longer than one wrap (26.5 hours) keeps its order.
func TestTSSourceUnwrapsByThePlaylistPosition(t *testing.T) {
	f := tsFix{"h264_aac", "seg-%d.ts", 4}
	var segs []TSSeg
	dir := t.TempDir()
	for i := range 4 {
		p := filepath.Join(dir, fmt.Sprintf("%d.ts", i))
		if err := os.WriteFile(p, f.seg(t, i), 0o644); err != nil {
			t.Fatal(err)
		}
		hint := int64(i) * 45000
		if i >= 2 {
			hint += 1 << 33 // the playlist says: one wrap later
		}
		segs = append(segs, TSSeg{Stretch: 0, Path: p, Hint: hint})
	}
	trs, err := (&tsSource{segs: segs, roles: []string{"vide"}}).Open(os.ReadFile)
	if err != nil {
		t.Fatal(err)
	}
	var base [4]int64
	for i := range base {
		fr, err := trs[0].Read(context.Background(), i, false)
		if err != nil {
			t.Fatal(err)
		}
		base[i] = fr.BaseDTS
	}
	if d := base[2] - base[1]; d < 1<<33 || d > 1<<33+90000 {
		t.Fatalf("segment 2 starts %d ticks after segment 1, want about 2^33", d)
	}
	if d := base[1] - base[0]; d <= 0 || d > 90000 {
		t.Fatalf("segment 1 starts %d ticks after segment 0", d)
	}
}

// Decrypting a stored segment gives back the clear twin's bytes exactly, the
// first block (which the IV decides) included.
func TestTSSourceDecryptsToTheClearBytes(t *testing.T) {
	segs := make([]TSSeg, 4)
	dir := t.TempDir()
	for i := range segs {
		p := filepath.Join(dir, fmt.Sprintf("%d.ts", i))
		if err := os.WriteFile(p, tsFix{"aes128", "seg-%d.ts", 4}.seg(t, i), 0o644); err != nil {
			t.Fatal(err)
		}
		segs[i] = TSSeg{Path: p, KeyURI: aesURI, IV: aesIV()}
	}
	key := func(string) ([]byte, error) { return aesKey, nil }
	for i := range segs {
		got, err := readTSSegment(os.ReadFile, key, segs[i])
		if err != nil {
			t.Fatal(err)
		}
		if want := (tsFix{"aes128_clear", "seg-%d.ts", 4}).seg(t, i); !bytes.Equal(got, want) {
			t.Fatalf("segment %d decrypts to other bytes than the clear twin", i)
		}
	}
}

// pesTimes calls fn for every PES packet header of the TS bytes b that
// carries a PTS, with pointers to the header's PTS and (when present) DTS.
func pesTimes(b []byte, fn func(pts *int64, dts *int64)) {
	for off := 0; off+188 <= len(b); off += 188 {
		p := b[off : off+188]
		if p[0] != 0x47 || p[1]&0x40 == 0 { // payload unit start only
			continue
		}
		i := 4
		if p[3]&0x20 != 0 {
			i += 1 + int(p[4])
		}
		if p[3]&0x10 == 0 || i+19 > 188 || p[i] != 0 || p[i+1] != 0 || p[i+2] != 1 || p[i+7]&0x80 == 0 {
			continue
		}
		pts := readPES(p[i+9:])
		var dts int64
		hasDTS := p[i+7]&0x40 != 0
		if hasDTS {
			dts = readPES(p[i+14:])
		}
		var dp *int64
		if hasDTS {
			dp = &dts
		}
		fn(&pts, dp)
		writePES(p[i+9:], pts, 0x20|boolBits(hasDTS, 0x10))
		if hasDTS {
			writePES(p[i+14:], dts, 0x10)
		}
	}
}

func boolBits(b bool, v byte) byte {
	if b {
		return v
	}
	return 0
}

func readPES(p []byte) int64 {
	return int64(p[0]>>1&7)<<30 | int64(p[1])<<22 | int64(p[2]>>1)<<15 | int64(p[3])<<7 | int64(p[4]>>1)
}

func writePES(p []byte, v int64, prefix byte) {
	v &= 1<<33 - 1
	p[0] = prefix<<0 | byte(v>>30&7)<<1 | 1
	p[1] = byte(v >> 22)
	p[2] = byte(v>>15&0x7F)<<1 | 1
	p[3] = byte(v >> 7)
	p[4] = byte(v&0x7F)<<1 | 1
}

// shiftTS returns b with every PES timestamp moved by d ticks, modulo 2^33.
func shiftTS(b []byte, d int64) []byte {
	out := append([]byte(nil), b...)
	pesTimes(out, func(pts, dts *int64) {
		*pts += d
		if dts != nil {
			*dts += d
		}
	})
	return out
}

// firstTS is the smallest PES timestamp in b.
func firstTS(b []byte) int64 {
	lo := int64(math.MaxInt64)
	pesTimes(append([]byte(nil), b...), func(pts, dts *int64) {
		lo = min(lo, *pts)
		if dts != nil {
			lo = min(lo, *dts)
		}
	})
	return lo
}

// A video and an audio Representation are separate sources. When the 33-bit
// timestamp wrap falls between the first video sample and the first audio
// sample, the two must still land on one clock: the file's tracks start
// where the unwrapped streams do, not 2^33 ticks (26.5 hours) apart.
func TestExportMPEGTSDemuxedRenditionsAcrossATimestampWrap(t *testing.T) {
	vf := tsFix{"demuxed", "video-%d.ts", 4}
	af := tsFix{"demuxed", "audio-%d.ts", 5}
	v0, a0 := firstTS(vf.seg(t, 0)), firstTS(af.seg(t, 0))
	// Move each stream so its first timestamp straddles 2^33: the video's
	// is one tick short of it, the audio's lands on it. That is one tick of
	// A/V difference, far below a frame.
	vShift, aShift := int64(1<<33)-v0-1, int64(1<<33)-a0
	t.Logf("first video ts %d, first audio ts %d", v0, a0)

	startsOf := func(shifted bool) (video, audio float64) {
		dir := t.TempDir()
		editBy := func(d int64) func(int, []byte) []byte {
			return func(i int, b []byte) []byte {
				if shifted {
					return shiftTS(b, d)
				}
				return b
			}
		}
		seedTS(t, dir, "c", "p", tsVideoRep, vf, tsOpts{edit: editBy(vShift)})
		seedTS(t, dir, "c", "p", tsAudioRep, af, tsOpts{edit: editBy(aShift)})
		f, _ := exportOK(t, dir, tsView(t, dir), sel("v", "a"))
		return tracksOf(f, "vide")[0].PTS(0), tracksOf(f, "soun")[0].PTS(0)
	}
	v, a := startsOf(false)
	wv, wa := startsOf(true)
	t.Logf("starts: plain video %.3f audio %.3f; across the wrap video %.3f audio %.3f", v, a, wv, wa)
	const frame = 1.0 / 24
	if d := math.Abs((wv - wa) - (v - a)); d > frame {
		t.Fatalf("across the wrap the tracks start %.3f s apart, %.3f s apart without it", wv-wa, v-a)
	}
}
