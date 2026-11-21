package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/export"
	"github.com/a840817a/sluice/internal/hlskey"
	"github.com/a840817a/sluice/internal/mp4mux/mp4muxtest"
	"github.com/a840817a/sluice/internal/store"
)

const tsFixtures = "../../testdata/ts"

func tsFile(t *testing.T, parts ...string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(append([]string{tsFixtures}, parts...)...))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// tsOrigin is a finished HLS stream (EXT-X-ENDLIST) serving fixture segments.
type tsOrigin struct {
	srv     *httptest.Server
	keyHits atomic.Int32
}

// startTSOrigin serves master as /master.m3u8 and a media playlist per name in
// playlists, which maps a playlist file to the segment files (from the
// fixture directory dir) it lists, with keyLine as its EXT-X-KEY when set.
func startTSOrigin(t *testing.T, master string, playlists map[string][]string, dir string, keyLine string) *tsOrigin {
	t.Helper()
	o := &tsOrigin{}
	mux := http.NewServeMux()
	mux.HandleFunc("/master.m3u8", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, master) })
	mux.HandleFunc("/key.bin", func(w http.ResponseWriter, r *http.Request) {
		o.keyHits.Add(1)
		w.Write([]byte("KKKKKKKKKKKKKKKK"))
	})
	for name, segs := range playlists {
		mux.HandleFunc("/"+name, func(w http.ResponseWriter, r *http.Request) {
			var b strings.Builder
			b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n")
			if keyLine != "" {
				b.WriteString(keyLine + "\n")
			}
			for _, s := range segs {
				fmt.Fprintf(&b, "#EXTINF:0.500,\n%s\n", s)
			}
			b.WriteString("#EXT-X-ENDLIST\n")
			fmt.Fprint(w, b.String())
		})
		for _, s := range segs {
			path := s
			mux.HandleFunc("/"+path, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "video/mp2t")
				w.Write(tsFile(t, dir, path))
			})
		}
	}
	o.srv = httptest.NewServer(mux)
	t.Cleanup(o.srv.Close)
	return o
}

func segList(prefix string, n int) []string {
	var out []string
	for i := range n {
		out = append(out, fmt.Sprintf("%s%d.ts", prefix, i))
	}
	return out
}

// tsHarness starts HLS channel "c" on origin and waits for VOD.
func tsHarness(t *testing.T, o *tsOrigin, keyMode string) *exportHarness {
	t.Helper()
	dataDir := t.TempDir()
	cfg := config.Config{
		Server: config.ServerConfig{BaseURL: "http://gw.test"},
		Store:  config.StoreConfig{DataDir: dataDir},
		Admin:  config.AdminConfig{Username: testAdminUser, Password: testAdminPass},
		Worker: config.WorkerConfig{FetchWorkers: 4, MaxRetriesStatic: 2},
		Window: config.WindowConfig{Depth: time.Hour},
	}
	mgr := newTestManager(t, cfg)
	if _, err := createChannel(mgr, context.Background(), "c", ch.Config{
		SourceType: ch.SourceHLS, KeyMode: keyMode, SourceURL: o.srv.URL + "/master.m3u8", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.StopAll)
	waitVOD(t, mgr)
	return &exportHarness{cfg: cfg, mgr: mgr, dataDir: dataDir,
		router: NewRouter(cfg, NewServer(cfg, mgr), NewAdminServer(context.Background(), mgr), UI{})}
}

func (h *exportHarness) preflight(t *testing.T, sel any) export.Preflight {
	t.Helper()
	w := h.do(t, http.MethodPost, "/admin/api/channels/c/exports/preflight", sel)
	if w.Code != http.StatusOK {
		t.Fatalf("preflight = %d %s", w.Code, w.Body.String())
	}
	return decode[export.Preflight](t, w)
}

// exportFile runs an export of sel and returns the downloaded file.
func (h *exportHarness) exportFile(t *testing.T, sel export.Selection) ([]byte, *mp4muxtest.File) {
	t.Helper()
	w := h.do(t, http.MethodPost, "/admin/api/channels/c/exports", sel)
	if w.Code != http.StatusAccepted {
		t.Fatalf("create = %d %s", w.Code, w.Body.String())
	}
	done := h.wait(t, decode[export.Job](t, w).ID)
	if done.State != export.StateCompleted {
		t.Fatalf("job = %+v %+v", done, done.Error)
	}
	file := h.do(t, http.MethodGet, "/admin/api/exports/"+done.ID+"/file", nil)
	if file.Code != http.StatusOK {
		t.Fatalf("download = %d", file.Code)
	}
	f, err := mp4muxtest.Read(file.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return file.Body.Bytes(), f
}

func refTS(t *testing.T, dir string) *mp4muxtest.File {
	t.Helper()
	f, err := mp4muxtest.Read(tsFile(t, dir, "ref.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func handlerTrack(f *mp4muxtest.File, h string) *mp4muxtest.Track {
	for _, tr := range f.Tracks {
		if tr.Handler == h {
			return tr
		}
	}
	return nil
}

func normNALs(au []byte) []byte {
	var out []byte
	for len(au) >= 4 {
		n := int(binary.BigEndian.Uint32(au))
		nal := au[4 : 4+n]
		au = au[4+n:]
		if typ := nal[0] & 0x1F; typ == 7 || typ == 8 || typ == 9 {
			continue
		}
		out = append(append(out, nal...), 0xFF, 0xFE)
	}
	return out
}

func assertSamplesOfRef(t *testing.T, got, ref *mp4muxtest.File) {
	t.Helper()
	for _, h := range []string{"vide", "soun"} {
		g, r := handlerTrack(got, h), handlerTrack(ref, h)
		if g == nil || r == nil || len(g.Samples) != len(r.Samples) {
			t.Fatalf("%s: tracks %v/%v", h, g != nil, r != nil)
		}
		for i := range g.Samples {
			a, b := g.Samples[i].Data, r.Samples[i].Data
			if h == "vide" {
				a, b = normNALs(a), normNALs(b)
			}
			if !bytes.Equal(a, b) {
				t.Fatalf("%s sample %d differs", h, i)
			}
			if d := (g.PTS(i) - g.PTS(0)) - (r.PTS(i) - r.PTS(0)); math.Abs(d) > 2.0/float64(g.Timescale) {
				t.Fatalf("%s sample %d: pts %v from the reference", h, i, d)
			}
		}
	}
}

func decodesClean(t *testing.T, data []byte) {
	t.Helper()
	bin, err := exec.LookPath("ffmpeg")
	if err != nil {
		if _, e := os.Stat("/opt/homebrew/bin/ffmpeg"); e != nil {
			t.Skip("ffmpeg is not installed")
		}
		bin = "/opt/homebrew/bin/ffmpeg"
	}
	p := filepath.Join(t.TempDir(), "x.mp4")
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(bin, "-v", "error", "-i", p, "-f", "null", "-").CombinedOutput(); err != nil || len(bytes.TrimSpace(out)) != 0 {
		t.Fatalf("ffmpeg: %v\n%s", err, out)
	}
}

const tsMasterMuxed = "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=100000,RESOLUTION=160x90,CODECS=\"avc1.4d400c,mp4a.40.2\"\nmedia.m3u8\n"

// A muxed MPEG-TS HLS channel is exported through the admin API, and the
// file holds the stream's access units.
func TestExportMPEGTSChannelEndToEnd(t *testing.T) {
	o := startTSOrigin(t, tsMasterMuxed, map[string][]string{"media.m3u8": segList("seg-", 4)}, "h264_aac", "")
	h := tsHarness(t, o, ch.KeyModeDecrypt)

	p := h.preflight(t, nil)
	if !p.Eligible || len(p.Included) != 2 {
		t.Fatalf("preflight = %+v", p)
	}
	var opt export.RepOption
	for _, op := range p.Options {
		if op.RepID == p.Default.VideoRep {
			opt = op
		}
	}
	if opt.Format != "ts" || opt.Kind != "video" || !opt.Muxed || opt.Codec != "avc1" || opt.AudioCodec != "mp4a" || opt.Width != 160 {
		t.Fatalf("option = %+v", opt)
	}
	data, f := h.exportFile(t, p.Default)
	assertSamplesOfRef(t, f, refTS(t, "h264_aac"))
	decodesClean(t, data)
}

// The playlist's variants are all "video" to the index; a demuxed audio
// rendition is found by its stream and is the default audio of the variant.
func TestExportMPEGTSDemuxedRenditionsEndToEnd(t *testing.T) {
	master := "#EXTM3U\n" +
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="English",LANGUAGE="en",DEFAULT=YES,URI="audio.m3u8"` + "\n" +
		`#EXT-X-STREAM-INF:BANDWIDTH=100000,RESOLUTION=160x90,CODECS="avc1.4d400c,mp4a.40.2",AUDIO="aud"` + "\nvideo.m3u8\n"
	o := startTSOrigin(t, master, map[string][]string{"video.m3u8": segList("video-", 4), "audio.m3u8": segList("audio-", 5)}, "demuxed", "")
	h := tsHarness(t, o, ch.KeyModeDecrypt)

	p := h.preflight(t, nil)
	if !p.Eligible || len(p.Default.AudioReps) != 1 {
		t.Fatalf("preflight = %+v", p)
	}
	kinds := map[string]string{}
	for _, op := range p.Options {
		kinds[op.RepID] = op.Kind
	}
	if kinds[p.Default.VideoRep] != "video" || kinds[p.Default.AudioReps[0]] != "audio" {
		t.Fatalf("kinds = %v default = %+v", kinds, p.Default)
	}
	data, f := h.exportFile(t, p.Default)
	assertSamplesOfRef(t, f, refTS(t, "h264_aac"))
	decodesClean(t, data)
}

// AES-128 passthrough keeps ciphertext on disk. The export decrypts it from
// the key the gateway stored, never asking the key server, and the samples
// are the clear twin's.
func TestExportMPEGTSAES128Passthrough(t *testing.T) {
	key := `#EXT-X-KEY:METHOD=AES-128,URI="key.bin",IV=0x00112233445566778899aabbccddeeff`
	o := startTSOrigin(t, tsMasterMuxed, map[string][]string{"media.m3u8": segList("seg-", 4)}, "aes128", key)
	h := tsHarness(t, o, ch.KeyModePassthrough)

	var stored int
	dir := store.ChannelDir(h.dataDir, "c")
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(path, ".ts") {
			b, _ := os.ReadFile(path)
			if len(b) > 0 && b[0] != 0x47 {
				stored++
			}
		}
		return nil
	})
	if stored != 4 {
		t.Fatalf("%d stored segments are ciphertext, want 4", stored)
	}
	hits := o.keyHits.Load()
	// Hash the segments and the stored keys, not the whole channel: the
	// channel reports VOD before the transition writes its local playlists,
	// and those writes would land between the two hashes.
	snapshot := func() string {
		keys, err := os.ReadFile(hlskey.KeyStorePath(h.dataDir, "c"))
		if err != nil {
			t.Fatal(err)
		}
		return hashDir(t, store.PeriodsDir(h.dataDir, "c")) + fmt.Sprintf("%x", sha256.Sum256(keys))
	}
	before := snapshot()
	// The key server goes away: the export must not need it.
	o.srv.Close()

	p := h.preflight(t, nil)
	if !p.Eligible {
		t.Fatalf("preflight = %+v", p.Reasons)
	}
	data, f := h.exportFile(t, p.Default)
	assertSamplesOfRef(t, f, refTS(t, "aes128_clear"))
	decodesClean(t, data)
	if o.keyHits.Load() != hits {
		t.Fatalf("the key server was asked %d times during the export", o.keyHits.Load()-hits)
	}
	if snapshot() != before {
		t.Fatal("the export changed the stored channel")
	}
}

// A SAMPLE-AES stream is passed through at ingest and refused for export.
func TestExportMPEGTSSampleAESIsRefused(t *testing.T) {
	key := `#EXT-X-KEY:METHOD=SAMPLE-AES,URI="key.bin",IV=0xD0751EDFB003EA35C389ADD87958526F`
	o := startTSOrigin(t, tsMasterMuxed, map[string][]string{"media.m3u8": segList("seg-", 2)}, "sample_aes", key)
	h := tsHarness(t, o, ch.KeyModeDecrypt)
	p := h.preflight(t, nil)
	if p.Eligible {
		t.Fatal("SAMPLE-AES must not be eligible")
	}
	w := h.do(t, http.MethodPost, "/admin/api/channels/c/exports", map[string]any{"video_rep": p.Options[0].RepID, "audio_reps": []string{}})
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "ts_sample_aes") {
		t.Fatalf("create = %d %s", w.Code, w.Body.String())
	}
}

// MPEG-2 video is refused with the codec named.
func TestExportMPEGTSUnsupportedCodecIsRefused(t *testing.T) {
	o := startTSOrigin(t, tsMasterMuxed, map[string][]string{"media.m3u8": segList("seg-", 4)}, "mpeg2", "")
	h := tsHarness(t, o, ch.KeyModeDecrypt)
	p := h.preflight(t, map[string]any{"video_rep": h.preflight(t, nil).Options[0].RepID, "audio_reps": []string{}})
	found := false
	for _, r := range p.Reasons {
		found = found || (r.Code == export.CodeUnsupportedCodec && strings.Contains(r.Detail, "mpeg2video"))
	}
	if p.Eligible || !found {
		t.Fatalf("preflight = %+v", p.Reasons)
	}
}
