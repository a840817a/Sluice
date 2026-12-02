package httpapi

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/cenc"
	"github.com/a840817a/sluice/internal/cenc/cenctest"
	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/dashdecrypt"
	"github.com/a840817a/sluice/internal/store"
)

// cencRotationKey is the key the live origin's later video segments rotate
// to with a seig sample group of their own; no init names its KID.
const cencRotationKey = "40404040404040404040404040404040:404142434445464748494a4b4c4d4e4f"

// rotatedVideo is clear video segment n encrypted as a cenc origin that
// rotated its key would serve it: every sample in the fragment's own seig
// group under cencRotationKey's KID.
func rotatedVideo(t *testing.T, o *cencOrigin, n int) []byte {
	t.Helper()
	return rotatedSegment(t, o, cencReps[0], cencVideoKey, n)
}

// rotatedSegment is rotatedVideo for segment n of rep, whose init names
// initKey's KID.
func rotatedSegment(t *testing.T, o *cencOrigin, rep cencRep, initKey string, n int) []byte {
	t.Helper()
	def := mustParseKey(t, initKey)
	rot := mustParseKey(t, cencRotationKey)
	clear := o.fixture(t, "clear", rep, fmt.Sprintf("seg-%d.m4s", n))
	// trun: its type, version and flags, then the sample count.
	at := bytes.Index(clear, []byte("trun"))
	if at < 0 {
		t.Fatalf("%s segment %d has no trun", rep.id, n)
	}
	index := make([]uint32, binary.BigEndian.Uint32(clear[at+8:]))
	for i := range index {
		index[i] = cenctest.LocalBase + 1
	}
	seg, err := cenctest.Rotate(clear, cenctest.Rotation{
		Default: cenctest.Group{Protected: true, IVSize: 16, KID: def.KID},
		Local:   []cenctest.Group{{Protected: true, IVSize: 8, KID: rot.KID}},
		Index:   index,
		Keys:    map[[16]byte][16]byte{def.KID: def.Value, rot.KID: rot.Value},
	})
	if err != nil {
		t.Fatal(err)
	}
	return seg
}

func mustParseKey(t *testing.T, s string) cenc.Key {
	t.Helper()
	k, err := cenc.ParseKey(s)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// servedClear reports whether the gateway serves video segment n with the
// clear fixture's samples.
func servedClear(f *fixture, o *cencOrigin, n int) bool {
	f.t.Helper()
	return servedClearRep(f, o, cencReps[0], n)
}

// servedClearRep is servedClear for segment n of rep.
func servedClearRep(f *fixture, o *cencOrigin, rep cencRep, n int) bool {
	t := f.t
	t.Helper()
	code, seg := f.get(segmentURL(rep, n))
	if code != http.StatusOK {
		return false
	}
	clear := o.fixture(t, "clear", rep, fmt.Sprintf("seg-%d.m4s", n))
	if !bytes.Equal(mdatOf(t, seg), mdatOf(t, clear)) {
		t.Fatalf("%s segment %d served with samples that differ from the clear fixture's", rep.id, n)
	}
	return true
}

// recordsRotationKID reports whether the decrypt.json of rep's
// AdaptationSet asID still records cencRotationKey's KID as withheld.
func recordsRotationKID(f *fixture, rep cencRep, asID string) bool {
	t := f.t
	t.Helper()
	mediaType, _, _ := strings.Cut(rep.dir, "/")
	state, err := os.ReadFile(filepath.Join(store.RepLocation{DataDir: f.DataDir, ChannelID: "c", MediaType: mediaType, ASID: asID, RepID: rep.id}.ASDir(),
		dashdecrypt.StateFileName))
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Contains(state, []byte(mustParseKey(t, cencRotationKey).KID.String()))
}

func missingKeyWarning(ws []dashdecrypt.Warning) (dashdecrypt.Warning, bool) {
	for _, w := range ws {
		if w.Kind == dashdecrypt.KindMissingKey {
			return w, true
		}
	}
	return dashdecrypt.Warning{}, false
}

// decryptWarningsOf reads channel c's decrypt warnings from its status.
func decryptWarningsOf(f *fixture) []dashdecrypt.Warning {
	f.t.Helper()
	return f.status("c").DecryptWarnings
}

// postAdmin posts to an admin route of channel c and fails the test unless
// it answers want.
func postAdmin(f *fixture, route string, want int) {
	f.t.Helper()
	if w := f.admin(http.MethodPost, "/admin/api/channels/c/"+route, nil); w.Code != want {
		f.t.Fatalf("POST %s: %d %s, want %d", route, w.Code, w.Body, want)
	}
}

// A live origin whose video segments 3 and 4 rotate to a KID no init names.
// With that key held they are decrypted like the rest. Without it they are
// withheld, the AdaptationSet stays clear and missing_key lists the KID;
// once the key is added the next poll fetches them again and the warning
// clears.
func TestDASHDecryptKeyRotation(t *testing.T) {
	rotKID := mustParseKey(t, cencRotationKey).KID.String()
	start := func(t *testing.T, keys ...string) (*cencOrigin, *fixture) {
		o := startCENCOrigin(t, "cenc", liveCENC(false))
		for _, n := range []int{3, 4} {
			o.extra.Store(fmt.Sprintf("v/seg-%d.m4s", n), rotatedVideo(t, o, n))
		}
		f := newFixture(t)
		f.createChannel("c", cencChannelConfig(o, keys...))
		return o, f
	}

	t.Run("key held", func(t *testing.T) {
		o, f := start(t, cencVideoKey, cencAudioKey, cencRotationKey)
		// Segments are fetched in parallel and published as each lands, so
		// segment 4 being served says nothing about 1 to 3: wait for all.
		waitFor(t, "video segments 1 to 4 to be served", func() bool {
			for n := 1; n <= 4; n++ {
				if !servedClear(f, o, n) {
					return false
				}
			}
			return true
		})
		if ws := decryptWarningsOf(f); len(ws) != 0 {
			t.Errorf("decrypt warnings = %+v, want none", ws)
		}
	})

	t.Run("key added later", func(t *testing.T) {
		o, f := start(t, cencVideoKey, cencAudioKey)
		f.waitStatus("c", "missing_key for the rotation KID", func(st ch.ChannelStatus) bool {
			w, ok := missingKeyWarning(st.DecryptWarnings)
			return ok && slices.Contains(w.KIDs, rotKID)
		})
		waitFor(t, "video segment 2 to be served", func() bool { return servedClear(f, o, 2) })
		w, _ := missingKeyWarning(decryptWarningsOf(f))
		if w.AdaptationSet != "0" || !slices.Equal(w.KIDs, []string{rotKID}) {
			t.Errorf("missing_key = %+v, want the video AdaptationSet and only %s", w, rotKID)
		}
		// Give the later polls time to show nothing changes without the key.
		stays(t, "video segments 3 and 4 unserved without their key", 1500*time.Millisecond, func() bool {
			for _, n := range []int{3, 4} {
				if code, _ := f.get(segmentURL(cencReps[0], n)); code == http.StatusOK {
					return false
				}
			}
			return true
		})
		if code, _ := f.get("/v1/channels/c/manifest.mpd"); code != http.StatusOK {
			t.Errorf("manifest: %d", code)
		}

		addKeys(f, cencRotationKey)
		waitFor(t, "video segments 3 and 4 to be served after the key was added", func() bool {
			return servedClear(f, o, 3) && servedClear(f, o, 4)
		})
		f.waitStatus("c", "the missing_key warning to clear", func(st ch.ChannelStatus) bool {
			_, ok := missingKeyWarning(st.DecryptWarnings)
			return !ok
		})
		if ws := decryptWarningsOf(f); len(ws) != 0 {
			t.Errorf("decrypt warnings = %+v, want none", ws)
		}
	})
}

// rotatingStaticOrigin is a static origin whose video segments 3 and 4
// rotate to cencRotationKey's KID, and whose last audio segment is held, so
// the channel keeps ingesting until the test releases it.
func rotatingStaticOrigin(t *testing.T) (*cencOrigin, func()) {
	o := startCENCOrigin(t, "cenc", nil)
	for _, n := range []int{3, 4} {
		o.extra.Store(fmt.Sprintf("v/seg-%d.m4s", n), rotatedVideo(t, o, n))
	}
	return o, o.hold(t, "a/seg-5.m4s")
}

// waitWithheld waits until video segments 3 and 4 were fetched and failed to
// decrypt, and the rotation KID is reported missing.
func waitWithheld(f *fixture, o *cencOrigin) {
	f.t.Helper()
	rotKID := mustParseKey(f.t, cencRotationKey).KID.String()
	f.waitStatus("c", "video segments 3 and 4 to be withheld", func(st ch.ChannelStatus) bool {
		w, ok := missingKeyWarning(st.DecryptWarnings)
		return ok && slices.Contains(w.KIDs, rotKID) && o.requests("v/seg-3.m4s") > 0 && o.requests("v/seg-4.m4s") > 0 &&
			st.Progress != nil && st.Progress.SegmentsFailed >= 2
	})
}

// A static origin's segments withheld for a rotation key are fetched again
// once the key is added while the channel still ingests, and the VOD it
// becomes holds them clear. Stopped instead, and restarted after the key
// was added, the channel enumerates the asset again and fetches them too.
func TestDASHDecryptStaticKeyRotation(t *testing.T) {
	t.Run("key added while ingesting", func(t *testing.T) {
		o, release := rotatingStaticOrigin(t)
		f := newFixture(t)
		f.createChannel("c", cencChannelConfig(o, cencVideoKey, cencAudioKey))
		waitWithheld(f, o)

		addKeys(f, cencRotationKey)
		waitFor(t, "video segments 3 and 4 to be fetched again", func() bool {
			return o.requests("v/seg-3.m4s") > 1 && o.requests("v/seg-4.m4s") > 1
		})
		release()
		f.waitMode("c", ch.ModeVOD.String())
		for n := 1; n <= 4; n++ {
			if !servedClear(f, o, n) {
				t.Errorf("video segment %d not served", n)
			}
		}
		if ws := decryptWarningsOf(f); len(ws) != 0 {
			t.Errorf("decrypt warnings = %+v, want none", ws)
		}
		// The VOD has nothing left to fetch for v, so its withholding ends
		// and no later start fetches again.
		waitFor(t, "decrypt.json to drop the rotation KID", func() bool { return !recordsRotationKID(f, cencReps[0], "0") })
	})

	t.Run("key added while stopped", func(t *testing.T) {
		o, release := rotatingStaticOrigin(t)
		f := newFixture(t)
		f.createChannel("c", cencChannelConfig(o, cencVideoKey, cencAudioKey))
		waitWithheld(f, o)
		if err := f.mgr.Stop("c"); err != nil {
			t.Fatal(err)
		}
		addKeys(f, cencRotationKey)
		release()
		postAdmin(f, "restart", http.StatusOK)
		f.waitMode("c", ch.ModeVOD.String())
		for n := 1; n <= 4; n++ {
			if !servedClear(f, o, n) {
				t.Errorf("video segment %d not served", n)
			}
		}
		if ws := decryptWarningsOf(f); len(ws) != 0 {
			t.Errorf("decrypt warnings = %+v, want none", ws)
		}
	})
}

// videoTimeline counts the segments the video Representation's
// SegmentTimeline names in a served DASH manifest.
func videoTimeline(t *testing.T, mpd []byte) int {
	t.Helper()
	var doc struct {
		Reps []struct {
			ID       string `xml:"id,attr"`
			Timeline []struct {
				R int `xml:"r,attr"`
			} `xml:"SegmentTemplate>SegmentTimeline>S"`
		} `xml:"Period>AdaptationSet>Representation"`
	}
	if err := xml.Unmarshal(mpd, &doc); err != nil {
		t.Fatalf("parse manifest: %v\n%s", err, mpd)
	}
	n := 0
	for _, r := range doc.Reps {
		if r.ID != cencReps[0].id {
			continue
		}
		for _, s := range r.Timeline {
			n += s.R + 1
		}
	}
	return n
}

// waitRefetchedIntoVOD waits until the VOD channel c serves video segments 3
// and 4 clear, reports no decrypt warning, and both its served manifest and
// the one it saved name all four video segments.
func waitRefetchedIntoVOD(f *fixture, o *cencOrigin) {
	t := f.t
	t.Helper()
	// Segments land in any order: wait for each one asserted.
	waitFor(t, "video segments 3 and 4 to be served clear", func() bool { return servedClear(f, o, 3) && servedClear(f, o, 4) })
	f.waitStatus("c", "the missing_key warning to clear", func(st ch.ChannelStatus) bool {
		_, ok := missingKeyWarning(st.DecryptWarnings)
		return !ok
	})
	waitFor(t, "the served VOD manifest to name four video segments", func() bool {
		code, mpd := f.get("/v1/channels/c/manifest.mpd")
		return code == http.StatusOK && videoTimeline(t, mpd) == cencReps[0].segments
	})
	waitFor(t, "the saved VOD manifest to name four video segments", func() bool {
		saved, err := os.ReadFile(filepath.Join(store.ChannelDir(f.DataDir, "c"), "manifest.mpd"))
		return err == nil && videoTimeline(t, saved) == cencReps[0].segments
	})
	if mode := f.status("c").Mode; mode != ch.ModeVOD.String() {
		t.Errorf("mode = %s, want %s", mode, ch.ModeVOD)
	}
	for n := 1; n <= 4; n++ {
		if !servedClear(f, o, n) {
			t.Errorf("video segment %d not served by the VOD", n)
		}
	}
	if ws := decryptWarningsOf(f); len(ws) != 0 {
		t.Errorf("decrypt warnings = %+v, want none", ws)
	}
}

// A channel that reached VOD with segments withheld for a rotation key
// fetches them again once the key is added, and its VOD then serves them
// and names them in its manifests. A channel stopped in VOD is not started
// by the key: its next start fetches them.
func TestDASHDecryptStaticKeyRotationAfterVOD(t *testing.T) {
	reachVOD := func(t *testing.T) (*cencOrigin, *fixture) {
		o, release := rotatingStaticOrigin(t)
		release()
		f := newFixture(t)
		f.createChannel("c", cencChannelConfig(o, cencVideoKey, cencAudioKey))
		f.waitMode("c", ch.ModeVOD.String())
		if _, ok := missingKeyWarning(decryptWarningsOf(f)); !ok {
			t.Fatalf("warnings = %+v, want missing_key", decryptWarningsOf(f))
		}
		code, mpd := f.get("/v1/channels/c/manifest.mpd")
		if n := videoTimeline(t, mpd); code != http.StatusOK || n != 2 {
			t.Fatalf("VOD manifest before the key: %d, %d video segments, want 200 and 2", code, n)
		}
		return o, f
	}

	t.Run("running", func(t *testing.T) {
		o, f := reachVOD(t)
		audio := o.requests("a/seg-1.m4s")
		addKeys(f, cencRotationKey)
		waitRefetchedIntoVOD(f, o)
		if n := o.requests("a/seg-1.m4s"); n != audio {
			t.Errorf("audio segment 1 requested %d times after the key, want %d: only the withheld representation is fetched", n, audio)
		}
	})

	t.Run("stopped", func(t *testing.T) {
		o, f := reachVOD(t)
		if err := f.mgr.Stop("c"); err != nil {
			t.Fatal(err)
		}
		fetched := o.requests("v/seg-3.m4s")
		addKeys(f, cencRotationKey)
		stays(t, "the stopped channel stays stopped after the key", 300*time.Millisecond, func() bool {
			return !f.status("c").Running && o.requests("v/seg-3.m4s") == fetched
		})
		postAdmin(f, "restart", http.StatusOK)
		waitRefetchedIntoVOD(f, o)
		// Fetched and republished, the segments leave decrypt.json, so the
		// next start has nothing to fetch again. That write follows the
		// saved manifests, so it is waited for too.
		waitFor(t, "decrypt.json to drop the rotation KID", func() bool { return !recordsRotationKID(f, cencReps[0], "0") })
		was := o.requests("v/seg-3.m4s")
		postAdmin(f, "restart", http.StatusOK)
		f.waitMode("c", ch.ModeVOD.String())
		stays(t, "video segment 3 not requested by a later start", 300*time.Millisecond, func() bool { return o.requests("v/seg-3.m4s") == was })
		for n := 1; n <= 4; n++ {
			if !servedClear(f, o, n) {
				t.Errorf("video segment %d not served after the later start", n)
			}
		}
	})
}

// A static VOD whose video and audio both rotate to a KID without a key
// from segment 3 on holds nothing of either past that point. Adding the key
// fetches every withheld segment of both tracks, and the VOD then serves the
// whole asset.
func TestDASHDecryptBothTracksRotateAfterVOD(t *testing.T) {
	video, audio := cencReps[0], cencReps[1]
	o := startCENCOrigin(t, "cenc", nil)
	for n := 3; n <= 5; n++ {
		if n <= video.segments {
			o.extra.Store(fmt.Sprintf("%s/seg-%d.m4s", video.id, n), rotatedSegment(t, o, video, cencVideoKey, n))
		}
		o.extra.Store(fmt.Sprintf("%s/seg-%d.m4s", audio.id, n), rotatedSegment(t, o, audio, cencAudioKey, n))
	}
	f := newFixture(t)
	f.createChannel("c", cencChannelConfig(o, cencVideoKey, cencAudioKey))
	f.waitMode("c", ch.ModeVOD.String())
	if _, ok := missingKeyWarning(decryptWarningsOf(f)); !ok {
		t.Fatalf("warnings = %+v, want missing_key", decryptWarningsOf(f))
	}
	for _, rep := range cencReps {
		if code, _ := f.get(segmentURL(rep, 3)); code == http.StatusOK {
			t.Fatalf("%s segment 3 served before its key", rep.id)
		}
	}

	addKeys(f, cencRotationKey)
	for _, rep := range cencReps {
		for n := 1; n <= rep.segments; n++ {
			waitFor(t, fmt.Sprintf("%s segment %d to be served clear", rep.id, n), func() bool { return servedClearRep(f, o, rep, n) })
		}
	}
	waitFor(t, "the saved VOD manifest to name every segment", func() bool {
		saved, err := os.ReadFile(filepath.Join(store.ChannelDir(f.DataDir, "c"), "manifest.mpd"))
		if err != nil {
			return false
		}
		_, periods := summarizeDASH(t, saved)
		return len(periods) == 1 && periods[0].Segments == video.segments+audio.segments
	})
	waitFor(t, "decrypt.json of both AdaptationSets to drop the rotation KID", func() bool {
		return !recordsRotationKID(f, video, "0") && !recordsRotationKID(f, audio, "1")
	})
	if ws := decryptWarningsOf(f); len(ws) != 0 {
		t.Errorf("decrypt warnings = %+v, want none", ws)
	}
}

// A withheld segment the origin fails to serve when the key is added is
// not given up: decrypt.json keeps the KID, and once the origin serves it
// again the next start fetches it, after which the KID goes.
func TestDASHDecryptRefetchRetriesWhatFailed(t *testing.T) {
	o, release := rotatingStaticOrigin(t)
	release()
	f := newFixture(t)
	f.createChannel("c", cencChannelConfig(o, cencVideoKey, cencAudioKey))
	f.waitMode("c", ch.ModeVOD.String())
	o.gone.Store("v/seg-4.m4s", struct{}{})
	before := o.requests("v/seg-4.m4s")

	addKeys(f, cencRotationKey)
	waitFor(t, "video segment 3 to be served clear", func() bool { return servedClear(f, o, 3) })
	waitFor(t, "the saved VOD manifest to name three video segments", func() bool {
		saved, err := os.ReadFile(filepath.Join(store.ChannelDir(f.DataDir, "c"), "manifest.mpd"))
		return err == nil && videoTimeline(t, saved) == 3
	})
	if o.requests("v/seg-4.m4s") <= before {
		t.Fatal("video segment 4 not requested again after the key")
	}
	if code, _ := f.get(segmentURL(cencReps[0], 4)); code == http.StatusOK {
		t.Fatal("video segment 4 served though the origin failed it")
	}
	if !recordsRotationKID(f, cencReps[0], "0") {
		t.Fatalf("%s dropped the rotation KID though segment 4 is still missing", dashdecrypt.StateFileName)
	}

	o.gone.Delete("v/seg-4.m4s")
	postAdmin(f, "restart", http.StatusOK)
	waitRefetchedIntoVOD(f, o)
	waitFor(t, "decrypt.json to drop the rotation KID", func() bool { return !recordsRotationKID(f, cencReps[0], "0") })
}

// Segments a refetch stored before a Stop cut it short, so before it
// rewrote the saved manifests, reach them at the next start, which has
// nothing left to fetch but republishes the VOD.
func TestDASHDecryptRefetchRepublishesWhatAStopLeft(t *testing.T) {
	o, release := rotatingStaticOrigin(t)
	release()
	f := newFixture(t)
	f.createChannel("c", cencChannelConfig(o, cencVideoKey, cencAudioKey))
	f.waitMode("c", ch.ModeVOD.String())
	if err := f.mgr.Stop("c"); err != nil {
		t.Fatal(err)
	}
	// What the cut-short refetch stored: segments 3 and 4, decrypted.
	loc := store.RepLocation{DataDir: f.DataDir, ChannelID: "c", MediaType: "video", ASID: "0", RepID: cencReps[0].id}
	for _, n := range []int{3, 4} {
		if err := store.Write(loc.SegmentPath(uint64(n), store.ExtFMP4), o.fixture(t, "clear", cencReps[0], fmt.Sprintf("seg-%d.m4s", n))); err != nil {
			t.Fatal(err)
		}
	}
	addKeys(f, cencRotationKey)
	fetched := o.requests("v/seg-3.m4s") + o.requests("v/seg-4.m4s")
	postAdmin(f, "restart", http.StatusOK)
	waitRefetchedIntoVOD(f, o)
	if n := o.requests("v/seg-3.m4s") + o.requests("v/seg-4.m4s"); n != fetched {
		t.Errorf("segments 3 and 4 requested %d times, want %d: they were on disk", n, fetched)
	}
	waitFor(t, "decrypt.json to drop the rotation KID", func() bool { return !recordsRotationKID(f, cencReps[0], "0") })
}

// liveCENCPastFixtures is liveCENC(false) with timeShiftBufferDepth tsbd,
// or none when empty, whose video timeline lists two segments past the
// four the fixtures hold, so the origin answers those 404.
func liveCENCPastFixtures(tsbd string) func(string) string {
	live := liveCENC(false)
	return func(mpd string) string {
		mpd = live(mpd)
		depth := ""
		if tsbd != "" {
			depth = ` timeShiftBufferDepth="` + tsbd + `"`
		}
		mpd = strings.Replace(mpd, ` timeShiftBufferDepth="PT1H"`, depth, 1)
		return strings.Replace(mpd, `<S d="6144" r="3"/>`, `<S d="6144" r="5"/>`, 1)
	}
}

// A live channel moved to VOD while its video segments 3 and 4 are
// withheld, and while the origin answered 404 for segments 5 and 6 it
// listed: adding the key, long after the live window that listed them has
// passed, fetches those two and nothing else. Segment 5 is not asked for
// though the origin serves it by then, and the VOD grows by the two
// withheld segments only. The last MPD the channel read before its VOD has
// a timeShiftBufferDepth of one second, or none (which the gateway takes as
// 30 seconds). The test does not wait for that window to pass: a refetch
// never reads the clock and its tasks carry no deadline
// (dashingest.Description.Locate), which TestLocateRebuildsRecordedSegments
// pins against a window long past and a recorded deadline long expired.
func TestDASHDecryptLiveKeyRotationAfterVOD(t *testing.T) {
	for _, tc := range []struct{ name, tsbd string }{
		{"short timeShiftBufferDepth", "PT1S"},
		{"no timeShiftBufferDepth", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// Ingest runs under an hour's window, so that how fast it keeps
			// up decides nothing; the MPD the VOD freezes on has the window
			// under test.
			o := startCENCOrigin(t, "cenc", liveCENCPastFixtures("PT1H"))
			for _, n := range []int{3, 4} {
				o.extra.Store(fmt.Sprintf("v/seg-%d.m4s", n), rotatedVideo(t, o, n))
			}
			f := newFixture(t)
			f.createChannel("c", cencChannelConfig(o, cencVideoKey, cencAudioKey))
			waitWithheld(f, o)
			waitFor(t, "video segments 1 and 2 to be served", func() bool { return servedClear(f, o, 1) && servedClear(f, o, 2) })
			waitFor(t, "video segments 5 and 6 to be requested", func() bool {
				return o.requests("v/seg-5.m4s") > 0 && o.requests("v/seg-6.m4s") > 0
			})
			var short atomic.Int32
			narrow := liveCENCPastFixtures(tc.tsbd)
			o.setEdit(func(mpd string) string { short.Add(1); return narrow(mpd) })
			// Polls are sequential: once a second one is served, the first
			// was accepted, and the channel's last MPD has the short window.
			waitFor(t, "the channel to poll the MPD with the window under test", func() bool { return short.Load() >= 2 })
			postAdmin(f, "transition-to-vod", http.StatusAccepted)
			f.waitMode("c", ch.ModeVOD.String())
			if _, mpd := f.get("/v1/channels/c/manifest.mpd"); videoTimeline(t, mpd) != 2 {
				t.Fatalf("VOD before the key names %d video segments, want 2", videoTimeline(t, mpd))
			}
			const probe = 20
			requested := func() map[string]int {
				out := make(map[string]int)
				for _, rep := range cencReps {
					for n := 1; n <= probe; n++ {
						p := fmt.Sprintf("%s/seg-%d.m4s", rep.id, n)
						out[p] = o.requests(p)
					}
				}
				return out
			}
			was := requested()
			o.extra.Store("v/seg-5.m4s", o.fixture(t, "cenc", cencReps[0], "seg-4.m4s"))
			addKeys(f, cencRotationKey)
			waitRefetchedIntoVOD(f, o)
			waitFor(t, "decrypt.json to drop the rotation KID", func() bool { return !recordsRotationKID(f, cencReps[0], "0") })
			// Give a refetch that would wrongly ask for more time to show.
			onlyWithheld := func(p string) bool { return p == "v/seg-3.m4s" || p == "v/seg-4.m4s" }
			stays(t, "no segment but the withheld ones is requested again", 300*time.Millisecond, func() bool {
				for p, n := range requested() {
					if !onlyWithheld(p) && n != was[p] {
						return false
					}
				}
				return true
			})
			for p, n := range requested() {
				switch p {
				case "v/seg-3.m4s", "v/seg-4.m4s":
					if n <= was[p] {
						t.Errorf("%s requested %d times, want more than %d", p, n, was[p])
					}
				default:
					if n != was[p] {
						t.Errorf("%s requested %d times after the key, want %d: only withheld segments are fetched", p, n, was[p])
					}
				}
			}
			if code, _ := f.get(segmentURL(cencReps[0], 5)); code == http.StatusOK {
				t.Error("video segment 5 served: the VOD grew by a segment it did not withhold")
			}
			if _, mpd := f.get("/v1/channels/c/manifest.mpd"); videoTimeline(t, mpd) != cencReps[0].segments {
				t.Errorf("VOD names %d video segments, want %d", videoTimeline(t, mpd), cencReps[0].segments)
			}
		})
	}
}

// On a channel that deletes what it ages out, a period every segment of
// which was withheld is one its VOD publishes nothing of. Adding the key
// does not fetch it, since it would come back as a block of withheld
// segments alone, but it does not forget it either: its segments stay
// recorded in decrypt.json. Only the index letting the period go, which it
// never did here, ends them.
func TestDASHDecryptRefetchKeepsAPeriodTheVODLacks(t *testing.T) {
	video, audio := cencReps[0], cencReps[1]
	o := startCENCOrigin(t, "cenc", nil)
	for n := 1; n <= 5; n++ {
		if n <= video.segments {
			o.extra.Store(fmt.Sprintf("%s/seg-%d.m4s", video.id, n), rotatedSegment(t, o, video, cencVideoKey, n))
		}
		o.extra.Store(fmt.Sprintf("%s/seg-%d.m4s", audio.id, n), rotatedSegment(t, o, audio, cencAudioKey, n))
	}
	f := newFixture(t, withConfig(func(c *config.Config) { c.Store.Cleanup = config.CleanupOnExpire }))
	cfg := cencChannelConfig(o, cencVideoKey, cencAudioKey)
	cfg.KeepAllSegments = ch.BoolPtr(false)
	f.createChannel("c", cfg)
	f.waitMode("c", ch.ModeVOD.String())
	waitFor(t, "decrypt.json to record both tracks' withheld segments", func() bool {
		return recordsRotationKID(f, video, "0") && recordsRotationKID(f, audio, "1")
	})
	fetched := o.requests("v/seg-1.m4s")

	addKeys(f, cencRotationKey)
	stays(t, "both tracks' withheld segments recorded and not fetched", time.Second, func() bool {
		return recordsRotationKID(f, video, "0") && recordsRotationKID(f, audio, "1") && o.requests("v/seg-1.m4s") == fetched
	})
	if code, _ := f.get(segmentURL(video, 1)); code == http.StatusOK {
		t.Error("video segment 1 served: the VOD grew by a period it did not hold")
	}
}

// Withheld segments a refetch stored stay recorded while the VOD's
// manifests could not be saved naming them, and leave the record only once
// a later start has saved them.
func TestDASHDecryptRefetchKeepsRecordUntilRepublished(t *testing.T) {
	o, release := rotatingStaticOrigin(t)
	release()
	f := newFixture(t)
	f.createChannel("c", cencChannelConfig(o, cencVideoKey, cencAudioKey))
	f.waitMode("c", ch.ModeVOD.String())
	waitFor(t, "decrypt.json to record the withheld segments", func() bool { return recordsRotationKID(f, cencReps[0], "0") })
	chDir := store.ChannelDir(f.DataDir, "c")
	if err := os.Chmod(chDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(chDir, 0o700) })

	addKeys(f, cencRotationKey)
	waitFor(t, "video segments 3 and 4 to be served clear", func() bool { return servedClear(f, o, 3) && servedClear(f, o, 4) })
	if saved, err := os.ReadFile(filepath.Join(chDir, "manifest.mpd")); err == nil && videoTimeline(t, saved) == 4 {
		t.Skip("the channel directory is still writable (running as root?)")
	}
	stays(t, "decrypt.json to keep the rotation KID while the manifests are unsaved", 1500*time.Millisecond, func() bool {
		return recordsRotationKID(f, cencReps[0], "0")
	})

	if err := os.Chmod(chDir, 0o700); err != nil {
		t.Fatal(err)
	}
	postAdmin(f, "restart", http.StatusOK)
	waitRefetchedIntoVOD(f, o)
	waitFor(t, "decrypt.json to drop the rotation KID", func() bool { return !recordsRotationKID(f, cencReps[0], "0") })
}

// A live channel restarted while segments are withheld reads the withheld
// KID back from decrypt.json: the missing_key warning survives even though
// the origin no longer lists those segments, and adding the key ends it
// although they can no longer be fetched.
func TestDASHDecryptWithheldSurvivesRestart(t *testing.T) {
	rotKID := mustParseKey(t, cencRotationKey).KID.String()
	o := startCENCOrigin(t, "cenc", liveCENC(false))
	for _, n := range []int{3, 4} {
		o.extra.Store(fmt.Sprintf("v/seg-%d.m4s", n), rotatedVideo(t, o, n))
	}
	f := newFixture(t)
	f.createChannel("c", cencChannelConfig(o, cencVideoKey, cencAudioKey))
	waitWithheld(f, o)
	// Written while the channel runs, not only when it stops.
	waitFor(t, "decrypt.json to record the withheld segments", func() bool { return recordsRotationKID(f, cencReps[0], "0") })
	if err := f.mgr.Stop("c"); err != nil {
		t.Fatal(err)
	}
	state, err := os.ReadFile(filepath.Join(store.RepLocation{DataDir: f.DataDir, ChannelID: "c", MediaType: "video", ASID: "0", RepID: "v"}.ASDir(),
		dashdecrypt.StateFileName))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(state, []byte(rotKID)) {
		t.Errorf("%s does not record the withheld KID:\n%s", dashdecrypt.StateFileName, state)
	}

	// The segments have left the origin's window.
	o.setEdit(liveCENC(true))
	postAdmin(f, "restart", http.StatusOK)
	ws := decryptWarningsOf(f)
	w, ok := missingKeyWarning(ws)
	if !ok || w.AdaptationSet != "0" || !slices.Equal(w.KIDs, []string{rotKID}) {
		t.Fatalf("after the restart: warnings %+v, want missing_key for %s", ws, rotKID)
	}

	addKeys(f, cencRotationKey)
	if w, ok := missingKeyWarning(decryptWarningsOf(f)); ok {
		t.Errorf("missing_key = %+v after its key was added", w)
	}
}

// A ciphertext AdaptationSet whose stored segments rotate to a KID without
// a key is not converted when its init's key arrives: missing_key names the
// rotation KID and the AdaptationSet stays as stored. An unrelated key
// changes nothing; the rotation key converts it.
func TestDASHDecryptConversionMissingRotationKey(t *testing.T) {
	rotKID := mustParseKey(t, cencRotationKey).KID.String()
	o := startCENCOrigin(t, "cenc", nil)
	for _, n := range []int{3, 4} {
		o.extra.Store(fmt.Sprintf("v/seg-%d.m4s", n), rotatedVideo(t, o, n))
	}
	f := newFixture(t)
	f.createChannel("c", cencChannelConfig(o, cencAudioKey))
	f.waitMode("c", ch.ModeVOD.String())
	video := cencReps[0]

	onlyRotationMissing := func() bool {
		ws := decryptWarningsOf(f)
		w, ok := missingKeyWarning(ws)
		return ok && w.AdaptationSet == "0" && slices.Equal(w.KIDs, []string{rotKID}) &&
			!slices.ContainsFunc(ws, func(w dashdecrypt.Warning) bool { return w.Kind == dashdecrypt.KindConversionFailed })
	}
	stillCiphertext := func() {
		t.Helper()
		if code, init := f.get(initURL(video)); code != http.StatusOK || !bytes.Equal(init, o.fixture(t, "cenc", video, "init.mp4")) {
			t.Errorf("video init: %d, want 200 with the origin's bytes", code)
		}
		if code, seg := f.get(segmentURL(video, 1)); code != http.StatusOK || !bytes.Equal(seg, o.fixture(t, "cenc", video, "seg-1.m4s")) {
			t.Errorf("video segment 1: %d, want 200 with the origin's ciphertext", code)
		}
	}

	addKeys(f, cencVideoKey)
	waitFor(t, "missing_key for the rotation KID only", onlyRotationMissing)
	stillCiphertext()

	addKeys(f, cencUnusedKey)
	stays(t, "only missing_key for the rotation KID after an unrelated key", 500*time.Millisecond, onlyRotationMissing)
	stillCiphertext()

	addKeys(f, cencRotationKey)
	waitFor(t, "the video AdaptationSet to be converted", func() bool {
		code, mpd := f.get("/v1/channels/c/manifest.mpd")
		return code == http.StatusOK && !bytes.Contains(mpd, []byte("ContentProtection"))
	})
	for n := 1; n <= 4; n++ {
		code, seg := f.get(segmentURL(video, n) + "?c=1")
		if code != http.StatusOK || !bytes.Equal(mdatOf(t, seg), mdatOf(t, o.fixture(t, "clear", video, fmt.Sprintf("seg-%d.m4s", n)))) {
			t.Errorf("converted video segment %d: %d, want 200 with the clear samples", n, code)
		}
	}
	for _, w := range decryptWarningsOf(f) {
		if w.Kind != dashdecrypt.KindKeyUnmatched {
			t.Errorf("warning %+v left after the conversion", w)
		}
	}
}
