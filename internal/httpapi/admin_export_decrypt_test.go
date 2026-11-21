package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/export"
	"github.com/a840817a/sluice/internal/mp4mux/mp4muxtest"
	"github.com/a840817a/sluice/internal/store"
)

// hashDir hashes the names and bytes of every file under dir.
func hashDir(t *testing.T, dir string) string {
	t.Helper()
	h := sha256.New()
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		fmt.Fprintf(h, "%s\n", rel)
		if !d.IsDir() {
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			h.Write(b)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// A decrypt channel whose audio key arrived after the asset went VOD keeps
// the audio as ciphertext while its MPD lists an audio representation with
// no stored init: the AdaptationSet is not converted until every listed
// representation's init is stored. Export decrypts it in memory with the key
// the channel holds now, and the stored files stay as they were.
func TestExportDecryptsCiphertextWhoseKeyArrivedAfterVOD(t *testing.T) {
	o := startCENCOrigin(t, "cenc", nil)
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
		SourceURL: o.srv.URL + "/manifest.mpd", KeyMode: ch.KeyModeDecrypt,
		ContentKeys: []string{cencVideoKey}, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.StopAll)
	waitVOD(t, mgr)
	if err := mgr.Stop("c"); err != nil {
		t.Fatal(err)
	}
	upstream := filepath.Join(store.ChannelDir(dataDir, "c"), "upstream.mpd")
	raw, err := os.ReadFile(upstream)
	if err != nil {
		t.Fatal(err)
	}
	const audioEnd = "</Representation>\n    </AdaptationSet>"
	if strings.Count(string(raw), audioEnd) != 1 {
		t.Fatalf("the saved MPD's audio AdaptationSet is not where the test expects it:\n%s", raw)
	}
	unstored := strings.Replace(string(raw), audioEnd, "</Representation>\n"+
		`      <Representation id="a2" codecs="mp4a.40.2" bandwidth="41625" audioSamplingRate="48000"/>`+
		"\n    </AdaptationSet>", 1)
	if err := os.WriteFile(upstream, []byte(unstored), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.AddContentKeys(context.Background(), "c", []string{cencAudioKey}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Restart(context.Background(), "c"); err != nil {
		t.Fatal(err)
	}
	waitVOD(t, mgr)
	h := &exportHarness{cfg: cfg, mgr: mgr, dataDir: dataDir,
		router: NewRouter(cfg, NewServer(cfg, mgr), NewAdminServer(context.Background(), mgr), UI{})}

	audio := cencAudioLoc(dataDir)
	stored, err := os.ReadFile(audio.SegmentPath(1, store.ExtFMP4))
	if err != nil || !bytes.Equal(stored, o.fixture(t, "cenc", cencReps[1], "seg-1.m4s")) {
		t.Fatalf("the audio must be stored as the origin's ciphertext: %v", err)
	}
	before := hashDir(t, store.PeriodsDir(dataDir, "c"))

	p := decode[export.Preflight](t, h.do(t, http.MethodPost, "/admin/api/channels/c/exports/preflight", nil))
	if !p.Eligible {
		t.Fatalf("preflight = %+v", p.Reasons)
	}
	var sawEncrypted bool
	for _, op := range p.Options {
		if op.RepID == "a" {
			sawEncrypted = op.Encrypted
		}
	}
	if !sawEncrypted {
		t.Fatalf("the audio option is not reported as encrypted: %+v", p.Options)
	}
	w := h.do(t, http.MethodPost, "/admin/api/channels/c/exports", p.Default)
	if w.Code != http.StatusAccepted {
		t.Fatalf("create = %d %s", w.Code, w.Body.String())
	}
	done := h.wait(t, decode[export.Job](t, w).ID)
	if done.State != export.StateCompleted {
		t.Fatalf("job = %+v %+v", done, done.Error)
	}
	file := h.do(t, http.MethodGet, "/admin/api/exports/"+done.ID+"/file", nil)
	out, err := mp4muxtest.Read(file.Body.Bytes())
	if err != nil || len(out.Tracks) != 2 {
		t.Fatalf("output: %v", err)
	}
	for i, rep := range cencReps {
		init := o.fixture(t, "clear", rep, "init.mp4")
		var segs [][]byte
		// The audio has a fifth segment the MPD does not list, which is stored too.
		files, _ := filepath.Glob(filepath.Join(cencFixtures, "clear", rep.dir, "seg-*.m4s"))
		for n := 1; n <= len(files); n++ {
			segs = append(segs, o.fixture(t, "clear", rep, fmt.Sprintf("seg-%d.m4s", n)))
		}
		want, err := mp4muxtest.ReadFragmented(init, segs...)
		if err != nil {
			t.Fatal(err)
		}
		got := out.Tracks[i]
		if len(got.Samples) != len(want.Samples) {
			t.Fatalf("%s: %d samples, want %d", rep.id, len(got.Samples), len(want.Samples))
		}
		for s := range want.Samples {
			if !bytes.Equal(got.Samples[s].Data, want.Samples[s].Data) {
				t.Fatalf("%s sample %d differs from the clear fixture", rep.id, s)
			}
		}
	}
	moov := file.Body.Bytes()[out.MoovOffset:out.MdatOffset]
	for _, typ := range []string{"encv", "enca", "sinf", "pssh", "senc", "saiz", "saio", "seig"} {
		if bytes.Contains(moov, []byte(typ)) {
			t.Errorf("moov holds %s", typ)
		}
	}
	if after := hashDir(t, store.PeriodsDir(dataDir, "c")); after != before {
		t.Error("the export changed the periods/ tree")
	}
}
