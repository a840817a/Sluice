package httpapi

import (
	"bytes"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/dashdecrypt"
	"github.com/a840817a/sluice/internal/store"
)

// Converting an AdaptationSet a DASH decrypt channel stored as ciphertext,
// once the key it lacked is added.

// cencAudioLoc is where channel "c" stores the fixtures' audio
// representation.
func cencAudioLoc(dataDir string) store.RepLocation {
	return store.RepLocation{DataDir: dataDir, ChannelID: "c", MediaType: "audio", ASID: "1", RepID: "a"}
}

// waitConverted waits for the audio AdaptationSet to be swapped in clear:
// its decrypt.json is on disk and the served manifest no longer protects it.
func waitConverted(f *fixture) {
	f.t.Helper()
	state := filepath.Join(cencAudioLoc(f.DataDir).ASDir(), dashdecrypt.StateFileName)
	waitFor(f.t, "the audio AdaptationSet to be converted", func() bool {
		if _, err := os.Stat(state); err != nil {
			return false
		}
		code, mpd := f.get("/v1/channels/c/manifest.mpd")
		return code == http.StatusOK && !bytes.Contains(mpd, []byte("ContentProtection"))
	})
}

// addKeys adds keys to channel c through the admin API.
func addKeys(f *fixture, keys ...string) {
	f.t.Helper()
	w := f.admin(http.MethodPost, "/admin/api/channels/c/keys", map[string][]string{"content_keys": keys})
	if w.Code != http.StatusOK {
		f.t.Fatalf("POST keys: %d %s", w.Code, w.Body)
	}
}

// assertConvertedOutput checks what a channel serves once its audio
// AdaptationSet is converted: clear audio under versioned URLs, a manifest
// without ContentProtection, HLS with every segment, and no warning left.
func assertConvertedOutput(f *fixture, o *cencOrigin) {
	t := f.t
	t.Helper()
	video, audio := cencReps[0], cencReps[1]
	for _, rep := range cencReps {
		assertDecrypted(t, f, o, rep, rep.segments)
	}

	code, body := f.get("/v1/channels/c/manifest.mpd")
	mpd := string(body)
	if code != http.StatusOK || strings.Contains(mpd, "ContentProtection") {
		t.Errorf("manifest: %d, want 200 without ContentProtection:\n%s", code, mpd)
	}
	videoAS, audioAS, _ := strings.Cut(mpd, `mimeType="audio/mp4"`)
	if !strings.Contains(audioAS, `/a/$Number%09d$.m4s?c=1"`) || !strings.Contains(audioAS, `/a.mp4?c=1"`) {
		t.Errorf("converted audio URLs carry no version:\n%s", mpd)
	}
	if strings.Contains(videoAS, "?c=") {
		t.Errorf("video, decrypted from its first file, has versioned URLs:\n%s", mpd)
	}

	if code, master := f.get("/v1/channels/c/master.m3u8"); code != http.StatusOK {
		t.Fatalf("master: %d, want 200 once every AdaptationSet is clear:\n%s", code, master)
	}
	for _, rep := range cencReps {
		code, pl := f.get("/v1/channels/c/media/" + rep.id + ".m3u8")
		// A live channel also publishes the audio's short fifth segment.
		n := strings.Count(string(pl), "#EXTINF:")
		if code != http.StatusOK || n < rep.segments {
			t.Errorf("%s playlist: %d with %d segments, want 200 with at least %d:\n%s", rep.id, code, n, rep.segments, pl)
		}
		versioned := strings.Count(string(pl), "?c=1")
		if want := map[string]int{video.id: 0, audio.id: n + 1}[rep.id]; versioned != want {
			t.Errorf("%s playlist has %d versioned URLs, want %d:\n%s", rep.id, versioned, want, pl)
		}
	}
	for i := 1; i <= audio.segments; i++ {
		if code, seg := f.get(segmentURL(audio, i) + "?c=1"); code != http.StatusOK ||
			!bytes.Equal(mdatOf(t, seg), mdatOf(t, o.fixture(t, "clear", audio, fmt.Sprintf("seg-%d.m4s", i)))) {
			t.Errorf("versioned audio segment %d: %d, want 200 with clear samples", i, code)
		}
	}

	if ws := f.status("c").DecryptWarnings; len(ws) != 0 {
		t.Errorf("decrypt warnings after conversion = %+v, want none", ws)
	}
}

// A VOD channel rewrites its saved manifest after the conversion it follows
// (Manager.afterConversion), so the file is waited for, not read at once: it
// must stop protecting the audio and, if wantURL is set, name it.
func waitSavedManifestClear(t *testing.T, saved, wantURL string) {
	t.Helper()
	waitFor(t, "the saved manifest to stop protecting the audio", func() bool {
		b, err := os.ReadFile(saved)
		return err == nil && !bytes.Contains(b, []byte("ContentProtection")) && bytes.Contains(b, []byte(wantURL))
	})
}

// The conversion removes its staging after it marks the AdaptationSet
// converted, which is what the served manifest and decrypt.json show; so the
// directory is waited for, and a staging that stays fails the test.
func assertNoStaging(f *fixture) {
	f.t.Helper()
	staging := filepath.Join(store.ChannelDir(f.DataDir, "c"), dashdecrypt.StagingDirName)
	waitFor(f.t, "the conversion's staging to be removed", func() bool {
		_, err := os.Stat(staging)
		return os.IsNotExist(err)
	})
}

// A live channel created with the video key only stores audio as
// ciphertext. Once the audio key is added, the stored audio is converted:
// the channel serves it clear under new URLs, signals no protection, opens
// HLS, and drops its warnings. Readers during the swap see a 404, the
// ciphertext or the clear segment, never anything else.
func TestDASHConvertLiveAfterKeysAdded(t *testing.T) {
	o := startCENCOrigin(t, "cenc", liveCENC(false))
	f := newFixture(t)
	f.createChannel("c", cencChannelConfig(o, cencVideoKey))
	audio := cencReps[1]
	for i := 1; i <= audio.segments; i++ {
		waitFor(t, fmt.Sprintf("audio segment %d", i), func() bool {
			code, _ := f.get(segmentURL(audio, i))
			return code == http.StatusOK
		})
	}
	if code, seg := f.get(segmentURL(audio, 1)); code != http.StatusOK || !bytes.Equal(seg, o.fixture(t, "cenc", audio, "seg-1.m4s")) {
		t.Fatalf("audio before the key: %d, want the origin's ciphertext", code)
	}
	if code, _ := f.get("/v1/channels/c/master.m3u8"); code == http.StatusOK {
		t.Fatal("HLS served before the audio key was added")
	}

	cipher := make(map[int][]byte)
	clear := make(map[int][]byte)
	for i := 1; i <= audio.segments; i++ {
		cipher[i] = o.fixture(t, "cenc", audio, fmt.Sprintf("seg-%d.m4s", i))
		clear[i] = mdatOf(t, o.fixture(t, "clear", audio, fmt.Sprintf("seg-%d.m4s", i)))
	}
	var bad atomic.Value
	stop := make(chan struct{})
	var readers sync.WaitGroup
	readers.Add(1)
	go func() {
		defer readers.Done()
		for {
			for i := 1; i <= audio.segments; i++ {
				select {
				case <-stop:
					return
				default:
				}
				for _, u := range []string{segmentURL(audio, i), segmentURL(audio, i) + "?c=1"} {
					code, seg := f.get(u)
					if code == http.StatusNotFound || bytes.Equal(seg, cipher[i]) {
						continue
					}
					if code != http.StatusOK || len(seg) != len(cipher[i]) || !bytes.Contains(seg, clear[i]) {
						bad.Store(fmt.Sprintf("%s: %d with %d bytes, neither ciphertext nor clear", u, code, len(seg)))
					}
				}
			}
		}
	}()

	addKeys(f, cencAudioKey)
	waitConverted(f)
	close(stop)
	readers.Wait()
	if msg := bad.Load(); msg != nil {
		t.Errorf("read during the swap: %s", msg)
	}
	if f.status("c").Mode != ch.ModeLive.String() {
		t.Fatal("channel is no longer live")
	}
	assertConvertedOutput(f, o)
	assertNoStaging(f)
}

// A channel that finished as VOD with its audio encrypted converts it when
// the key is added: the served manifest and the saved one lose the audio's
// ContentProtection, and HLS opens.
func TestDASHConvertVODAfterKeysAdded(t *testing.T) {
	o := startCENCOrigin(t, "cenc", nil)
	f := newFixture(t)
	f.createChannel("c", cencChannelConfig(o, cencVideoKey))
	f.waitMode("c", ch.ModeVOD.String())
	saved := filepath.Join(store.ChannelDir(f.DataDir, "c"), "manifest.mpd")
	if b, err := os.ReadFile(saved); err != nil || !bytes.Contains(b, []byte("ContentProtection")) {
		t.Fatalf("saved manifest before the key: %v, want one protecting the audio", err)
	}
	if code, mpd := f.get("/v1/channels/c/manifest.mpd"); code != http.StatusOK || !bytes.Contains(mpd, []byte("ContentProtection")) {
		t.Fatalf("served manifest before the key: %d, want one protecting the audio", code)
	}
	if code, _ := f.get("/v1/channels/c/master.m3u8"); code == http.StatusOK {
		t.Fatal("HLS served before the audio key was added")
	}

	addKeys(f, cencAudioKey)
	waitConverted(f)
	assertConvertedOutput(f, o)
	assertNoStaging(f)
	waitSavedManifestClear(t, saved, "a.mp4?c=1")
}

// dirDataBytes sums every regular file under channel c's directory.
func dirDataBytes(t *testing.T, dataDir string) int64 {
	t.Helper()
	var sum int64
	err := filepath.WalkDir(store.ChannelDir(dataDir, "c"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		info, err := d.Info()
		if err == nil {
			sum += info.Size()
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return sum
}

// A conversion ends with a walk of the channel's directory: the figure the
// status reports follows what the conversion wrote, which no segment write
// reported.
func TestDASHConvertAsksForAWalk(t *testing.T) {
	o := startCENCOrigin(t, "cenc", nil)
	f := newFixture(t)
	f.createChannel("c", cencChannelConfig(o, cencVideoKey))
	f.waitMode("c", ch.ModeVOD.String())
	f.waitStatus("c", "the channel's disk to match its directory", func(st ch.ChannelStatus) bool {
		return st.Disk != nil && st.Disk.DataBytes == dirDataBytes(t, f.DataDir)
	})
	before := dirDataBytes(t, f.DataDir)

	addKeys(f, cencAudioKey)
	waitConverted(f)
	assertNoStaging(f)
	waitSavedManifestClear(t, filepath.Join(store.ChannelDir(f.DataDir, "c"), "manifest.mpd"), "a.mp4?c=1")
	after := dirDataBytes(t, f.DataDir)
	if after == before {
		t.Fatalf("the directory holds %d bytes before and after the conversion; the test cannot tell a walk", after)
	}
	f.waitStatus("c", "the channel's disk to follow the conversion", func(st ch.ChannelStatus) bool {
		return st.Disk != nil && st.Disk.DataBytes == dirDataBytes(t, f.DataDir)
	})
}

// Keys added while the channel is stopped are stored only; the channel
// converts what they complete when it starts again.
func TestDASHConvertKeysAddedWhileStopped(t *testing.T) {
	o := startCENCOrigin(t, "cenc", nil)
	f := newFixture(t)
	f.createChannel("c", cencChannelConfig(o, cencVideoKey))
	f.waitMode("c", ch.ModeVOD.String())
	if err := f.mgr.Stop("c"); err != nil {
		t.Fatal(err)
	}
	addKeys(f, cencAudioKey)
	if _, err := os.Stat(filepath.Join(cencAudioLoc(f.DataDir).ASDir(), dashdecrypt.StateFileName)); !os.IsNotExist(err) {
		t.Fatalf("stopped channel converted: %v", err)
	}

	if w := f.admin(http.MethodPost, "/admin/api/channels/c/restart", nil); w.Code != http.StatusOK {
		t.Fatalf("POST restart: %d %s", w.Code, w.Body)
	}
	waitConverted(f)
	assertConvertedOutput(f, o)
	assertNoStaging(f)
	saved := filepath.Join(store.ChannelDir(f.DataDir, "c"), "manifest.mpd")
	waitSavedManifestClear(t, saved, "")
}

// A channel restarted in VOD without its saved origin MPD starts VOD failed
// and lists no representations, so it converts nothing. The retry that
// finds the MPD again converts what keys stored while stopped complete,
// without another key being added.
func TestDASHConvertAfterRestoredVODRetry(t *testing.T) {
	o := startCENCOrigin(t, "cenc", nil)
	f := newFixture(t)
	f.createChannel("c", cencChannelConfig(o, cencVideoKey))
	f.waitMode("c", ch.ModeVOD.String())
	if err := f.mgr.Stop("c"); err != nil {
		t.Fatal(err)
	}
	addKeys(f, cencAudioKey)
	originMPD := store.ChannelOriginMPDPath(f.DataDir, "c")
	aside := originMPD + ".aside"
	if err := os.Rename(originMPD, aside); err != nil {
		t.Fatal(err)
	}

	if w := f.admin(http.MethodPost, "/admin/api/channels/c/restart", nil); w.Code != http.StatusOK {
		t.Fatalf("POST restart: %d %s", w.Code, w.Body)
	}
	f.waitMode("c", ch.ModeVODFailed.String())
	if err := os.Rename(aside, originMPD); err != nil {
		t.Fatal(err)
	}
	postAdmin(f, "transition-to-vod", http.StatusAccepted)
	f.waitMode("c", ch.ModeVOD.String())
	waitConverted(f)
	assertConvertedOutput(f, o)
	assertNoStaging(f)
}

// A conversion that fails leaves the audio exactly as stored and served,
// protected in the manifest, and says so in a conversion_failed warning.
func TestDASHConvertFailureKeepsCiphertext(t *testing.T) {
	o := startCENCOrigin(t, "cenc", nil)
	f := newFixture(t)
	f.createChannel("c", cencChannelConfig(o, cencVideoKey))
	f.waitMode("c", ch.ModeVOD.String())
	audio := cencReps[1]
	corrupt := o.fixture(t, "cenc", audio, "seg-2.m4s")[:100]
	if err := os.WriteFile(cencAudioLoc(f.DataDir).SegmentPath(2, store.ExtFMP4), corrupt, 0o644); err != nil {
		t.Fatal(err)
	}

	addKeys(f, cencAudioKey)
	f.waitStatus("c", "conversion_failed", func(st ch.ChannelStatus) bool {
		for _, w := range st.DecryptWarnings {
			if w.Kind == dashdecrypt.KindConversionFailed && w.AdaptationSet == "1" {
				return true
			}
		}
		return false
	})

	for i := 1; i <= audio.segments; i++ {
		want := o.fixture(t, "cenc", audio, fmt.Sprintf("seg-%d.m4s", i))
		if i == 2 {
			want = corrupt
		}
		if code, seg := f.get(segmentURL(audio, i)); code != http.StatusOK || !bytes.Equal(seg, want) {
			t.Errorf("audio segment %d: %d, want 200 with the bytes stored before", i, code)
		}
	}
	if code, init := f.get(initURL(audio)); code != http.StatusOK || !bytes.Equal(init, o.fixture(t, "cenc", audio, "init.mp4")) {
		t.Errorf("audio init: %d, want the stored ciphertext init", code)
	}
	if _, mpd := f.get("/v1/channels/c/manifest.mpd"); !bytes.Contains(mpd, []byte("ContentProtection")) || bytes.Contains(mpd, []byte("?c=")) {
		t.Errorf("manifest after a failed conversion lost the audio's protection or versioned its URLs:\n%s", mpd)
	}
	if code, _ := f.get("/v1/channels/c/master.m3u8"); code == http.StatusOK {
		t.Error("HLS served with the audio still encrypted")
	}
	assertNoStaging(f)
}
