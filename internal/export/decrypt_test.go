package export

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/a840817a/sluice/internal/cenc"
	"github.com/a840817a/sluice/internal/cenc/cenctest"
	"github.com/a840817a/sluice/internal/mp4mux"
	"github.com/a840817a/sluice/internal/mp4mux/mp4muxtest"
	"github.com/a840817a/sluice/internal/store"
)

// fixtureKeys are the keys of testdata/cenc/keys.txt.
func fixtureKeys(t *testing.T) cenc.KeySet {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(fixtures, "keys.txt"))
	if err != nil {
		t.Fatal(err)
	}
	ks := cenc.KeySet{}
	for _, line := range strings.Split(string(raw), "\n") {
		if line = strings.TrimSpace(line); line == "" || line[0] == '#' {
			continue
		}
		k, err := cenc.ParseKey(line)
		if err != nil {
			t.Fatal(err)
		}
		ks[k.KID] = k.Value
	}
	if len(ks) != 2 {
		t.Fatalf("keys.txt holds %d keys, want 2", len(ks))
	}
	return ks
}

// decryptView describes a DASH decrypt channel holding ks.
func decryptView(v View, ks cenc.KeySet) View {
	v.DecryptMode = true
	v.Keys = ks.Lookup
	return v
}

// export runs an Export of s through a Runner and returns the ended job and,
// when it completed, the file.
func runExport(t *testing.T, dir string, v View, s Selection) (Job, []byte) {
	t.Helper()
	r := directRunner(t, dir, func() View { return v })
	job, err := r.Enqueue("c", s, 1)
	if err != nil {
		t.Fatal(err)
	}
	j := waitDone(t, r, job.ID)
	if j.State != StateCompleted {
		return j, nil
	}
	path, _, err := r.File(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return j, data
}

// clearTrack reads Representation rep of the clear fixture the way a reader of the origin's
// own fragments would.
func clearTrack(t *testing.T, rep fixRep) *mp4muxtest.Track {
	t.Helper()
	src := filepath.Join(fixtures, "clear", rep.dir)
	init, err := os.ReadFile(filepath.Join(src, "init.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	segs, _ := filepath.Glob(filepath.Join(src, "seg-*.m4s"))
	var data [][]byte
	for n := 1; n <= len(segs); n++ {
		b, err := os.ReadFile(filepath.Join(src, fmt.Sprintf("seg-%d.m4s", n)))
		if err != nil {
			t.Fatal(err)
		}
		data = append(data, b)
	}
	tr, err := mp4muxtest.ReadFragmented(init, data...)
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

// assertClearSamples checks that track holds the clear fixture's samples,
// repeated copies times. Durations are compared for one copy only: the muxer
// stretches the last sample of a Period to meet the next one.
func assertClearSamples(t *testing.T, got *mp4muxtest.Track, rep fixRep, copies int) {
	t.Helper()
	want := clearTrack(t, rep)
	if len(got.Samples) != copies*len(want.Samples) {
		t.Fatalf("%s: %d samples, want %d", rep.id, len(got.Samples), copies*len(want.Samples))
	}
	for i, g := range got.Samples {
		w := want.Samples[i%len(want.Samples)]
		if !bytes.Equal(g.Data, w.Data) || (copies == 1 && g.Dur != w.Dur) || g.Sync != w.Sync || g.CTSOff != w.CTSOff {
			t.Fatalf("%s sample %d differs from the clear fixture (len %d/%d dur %d/%d sync %v/%v)",
				rep.id, i, len(g.Data), len(w.Data), g.Dur, w.Dur, g.Sync, w.Sync)
		}
	}
}

// assertNoProtection checks that the file's moov describes clear media.
func assertNoProtection(t *testing.T, data []byte, f *mp4muxtest.File, entries ...string) {
	t.Helper()
	moov := data[f.MoovOffset:f.MdatOffset]
	for _, typ := range []string{"encv", "enca", "sinf", "frma", "schm", "tenc", "pssh", "senc", "saiz", "saio", "seig", "sbgp", "sgpd"} {
		if bytes.Contains(moov, []byte(typ)) {
			t.Errorf("moov still holds %s", typ)
		}
	}
	if len(entries) == 0 {
		entries = []string{"avc1", "mp4a"}
	}
	for _, typ := range entries {
		if !bytes.Contains(moov, []byte(typ)) {
			t.Errorf("moov has no %s sample entry", typ)
		}
	}
}

// hashTree hashes every file under dir/c except the exports, names included.
func hashTree(t *testing.T, dir string) string {
	t.Helper()
	h := sha256.New()
	err := filepath.WalkDir(filepath.Join(dir, "c"), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		if strings.HasPrefix(rel, filepath.Join("c", "exports")) {
			return nil
		}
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

// A DASH decrypt channel's AdaptationSets that are still ciphertext on disk
// export as the clear fixture's samples, in a file with no protection boxes,
// and the stored files are not touched.
func TestExportDecryptsStoredCiphertext(t *testing.T) {
	for _, scheme := range []string{"cenc", "cbcs"} {
		t.Run(scheme, func(t *testing.T) {
			dir := t.TempDir()
			seed(t, dir, "c", "p", scheme, videoRep, audioRep)
			before := hashTree(t, dir)
			v := decryptView(vodView(t, dir, "c"), fixtureKeys(t))

			p := Inspect(v, Selection{})
			if !p.Eligible {
				t.Fatalf("not eligible: %+v", p.Reasons)
			}
			if !p.Options[0].Encrypted && !p.Options[1].Encrypted {
				t.Fatal("options do not report the stored media as encrypted")
			}
			j, data := runExport(t, dir, v, sel("v", "a"))
			if j.State != StateCompleted {
				t.Fatalf("job = %+v %+v", j, j.Error)
			}
			f, err := mp4muxtest.Read(data)
			if err != nil || len(f.Tracks) != 2 {
				t.Fatalf("output: %v", err)
			}
			assertClearSamples(t, f.Tracks[0], videoRep, 1)
			assertClearSamples(t, f.Tracks[1], audioRep, 1)
			assertNoProtection(t, data, f)
			if after := hashTree(t, dir); after != before {
				t.Fatal("an export changed the stored files")
			}
		})
	}
}

// Only the stored bytes decide: a directory the conversion of ADR-0010
// already rewrote (clear init, segments with free boxes) exports with no key
// and in passthrough mode, and joins a Period that is still ciphertext.
func TestExportConvertedDirectory(t *testing.T) {
	dir := t.TempDir()
	ks := fixtureKeys(t)
	seed(t, dir, "c", "p", "cenc", videoRep, audioRep)
	seed(t, dir, "c", "q", "cenc", videoRep, audioRep)
	for _, r := range []fixRep{videoRep, audioRep} {
		l := loc(dir, "c", "p", r)
		raw, _ := os.ReadFile(l.InitPath())
		tps, err := cenc.ReadInitProtection(raw)
		if err != nil || len(tps) != 1 {
			t.Fatal(err, tps)
		}
		clear, err := cenc.ClearInit(raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(l.InitPath(), clear, 0o644); err != nil {
			t.Fatal(err)
		}
		segs, _ := filepath.Glob(filepath.Join(l.Dir(), "*.m4s"))
		for _, s := range segs {
			b, _ := os.ReadFile(s)
			if err := cenc.DecryptSegment(b, tps[0], ks.Lookup); err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(b, []byte("free")) || bytes.Contains(b, []byte("senc")) {
				t.Fatalf("%s: a converted segment has free boxes where senc was", s)
			}
			if err := os.WriteFile(s, b, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Period p alone needs nothing from the channel.
	only := Selection{VideoRep: "v", AudioReps: []string{"a"}, PeriodID: "p"}
	if p := Inspect(vodView(t, dir, "c"), only); !p.Eligible {
		t.Fatalf("a converted Period must export without keys: %v", codes(p.Reasons))
	}
	j, data := runExport(t, dir, vodView(t, dir, "c"), only)
	if j.State != StateCompleted {
		t.Fatalf("job = %+v %+v", j, j.Error)
	}
	f, err := mp4muxtest.Read(data)
	if err != nil {
		t.Fatal(err)
	}
	assertClearSamples(t, f.Tracks[0], videoRep, 1)
	assertClearSamples(t, f.Tracks[1], audioRep, 1)
	assertNoProtection(t, data, f)

	// Both Periods: q is ciphertext, so the channel needs its keys.
	v := vodView(t, dir, "c")
	v.DocOrder = []string{"p", "q"}
	if p := Inspect(v, sel("v", "a")); !hasCode(p.Reasons, CodePassthroughEncrypted) {
		t.Fatalf("reasons = %v, want passthrough_encrypted for the ciphertext Period", codes(p.Reasons))
	}
	j, data = runExport(t, dir, decryptView(v, ks), sel("v", "a"))
	if j.State != StateCompleted {
		t.Fatalf("job = %+v %+v", j, j.Error)
	}
	if f, err = mp4muxtest.Read(data); err != nil {
		t.Fatal(err)
	}
	assertClearSamples(t, f.Tracks[0], videoRep, 2)
	assertClearSamples(t, f.Tracks[1], audioRep, 2)
	assertNoProtection(t, data, f)
}

func TestInspectMissingKeyNamesTheKID(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, "c", "p", "cenc", videoRep, audioRep)
	ks := fixtureKeys(t)
	audioKID, _ := cenc.ParseKey("20202020202020202020202020202020:ffeeddccbbaa99887766554433221100")
	delete(ks, audioKID.KID)
	p := Inspect(decryptView(vodView(t, dir, "c"), ks), sel("v", "a"))
	if p.Eligible || len(p.Reasons) != 1 || p.Reasons[0].Code != CodeMissingKey || p.Reasons[0].RepID != "a" ||
		!strings.Contains(p.Reasons[0].Detail, audioKID.KID.String()) {
		t.Fatalf("reasons = %+v", p.Reasons)
	}
	// The video alone does not need the audio's key.
	if p := Inspect(decryptView(vodView(t, dir, "c"), ks), sel("v")); !p.Eligible {
		t.Fatalf("video alone: %+v", p.Reasons)
	}
	// Nor does the lookup being absent make a ciphertext selectable.
	if p := Inspect(decryptView(vodView(t, dir, "c"), nil), sel("v")); !hasCode(p.Reasons, CodeMissingKey) {
		t.Fatalf("no keys: %+v", p.Reasons)
	}
}

func kid(b byte) [16]byte {
	var k [16]byte
	for i := range k {
		k[i] = b
	}
	return k
}

// rotatedVideo stores the cenc video with segment 1 re-encrypted by
// cenctest: its samples move to KIDs 0x40 and 0x50 through the fragment's
// own sample groups, which no init names. initGroups, when set, are also put
// in the init's seig sample group.
func rotatedVideo(t *testing.T, dir string, initGroups []cenctest.Group) cenc.KeySet {
	t.Helper()
	seed(t, dir, "c", "p", "cenc", videoRep)
	l := loc(dir, "c", "p", videoRep)
	ks := fixtureKeys(t)
	k2, k3 := cenc.KID(kid(0x40)), cenc.KID(kid(0x50))
	ks[k2] = [16]byte{0x41, 0x42, 0x43, 0x44, 0x45, 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c, 0x4d, 0x4e, 0x4f, 0x40}
	ks[k3] = [16]byte{0x51, 0x52, 0x53, 0x54, 0x55, 0x56, 0x57, 0x58, 0x59, 0x5a, 0x5b, 0x5c, 0x5d, 0x5e, 0x5f, 0x50}

	if len(initGroups) > 0 {
		init, _ := os.ReadFile(l.InitPath())
		stbl := []string{"moov", "trak", "mdia", "minf", "stbl"}
		var err error
		if init, err = cenctest.Insert(init, stbl, cenctest.Sgpd(initGroups)); err != nil {
			t.Fatal(err)
		}
		if init, err = cenctest.Insert(init, stbl, cenctest.Sbgp(nil)); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(l.InitPath(), init, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	clear, err := os.ReadFile(filepath.Join(fixtures, "clear", videoRep.dir, "seg-1.m4s"))
	if err != nil {
		t.Fatal(err)
	}
	idx := make([]uint32, 12)
	for i := range idx {
		idx[i] = []uint32{0, cenctest.LocalBase + 1, cenctest.LocalBase + 2}[i/4]
	}
	keys := map[[16]byte][16]byte{}
	for k, v := range ks {
		keys[k] = v
	}
	seg, err := cenctest.Rotate(clear, cenctest.Rotation{
		Default: cenctest.Group{Protected: true, IVSize: 16, KID: kid(0x10)},
		Local: []cenctest.Group{
			{Protected: true, IVSize: 8, KID: kid(0x40)},
			{Protected: true, IVSize: 16, KID: kid(0x50)},
		},
		Index: idx,
		Keys:  keys,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.SegmentPath(1, store.ExtFMP4), seg, 0o644); err != nil {
		t.Fatal(err)
	}
	return ks
}

// Key rotation through a fragment's own sample groups: every KID's key is
// used, and the samples come out clear.
func TestExportDecryptsKeyRotation(t *testing.T) {
	dir := t.TempDir()
	ks := rotatedVideo(t, dir, nil)
	j, data := runExport(t, dir, decryptView(vodView(t, dir, "c"), ks), sel("v"))
	if j.State != StateCompleted {
		t.Fatalf("job = %+v %+v", j, j.Error)
	}
	f, err := mp4muxtest.Read(data)
	if err != nil {
		t.Fatal(err)
	}
	assertClearSamples(t, f.Tracks[0], videoRep, 1)
	assertNoProtection(t, data, f, "avc1")
}

// A KID only a segment names cannot be known before the segment is read, so
// the job, not the preflight, finds it missing.
func TestExportMissingRotationKIDFailsTheJob(t *testing.T) {
	dir := t.TempDir()
	ks := rotatedVideo(t, dir, nil)
	delete(ks, cenc.KID(kid(0x50)))
	v := decryptView(vodView(t, dir, "c"), ks)
	if p := Inspect(v, sel("v")); !p.Eligible {
		t.Fatalf("preflight cannot see a KID only a moof names: %+v", p.Reasons)
	}
	before := hashTree(t, dir)
	j, data := runExport(t, dir, v, sel("v"))
	if j.State != StateFailed || j.Error == nil || j.Error.Code != CodeMissingKey || data != nil {
		t.Fatalf("job = %+v %+v", j, j.Error)
	}
	if !strings.Contains(j.Error.Detail, cenc.KID(kid(0x50)).String()) {
		t.Fatalf("detail %q does not name the KID", j.Error.Detail)
	}
	for _, n := range listDir(t, exportsDir(dir)) {
		if strings.HasSuffix(n, ".mp4") || strings.HasSuffix(n, ".tmp") {
			t.Fatalf("a failed export left %s", n)
		}
	}
	if hashTree(t, dir) != before {
		t.Fatal("the stored files changed")
	}
}

// A KID the init's own seig group names is known up front: the preflight
// refuses it.
func TestInspectMissingInitRotationKID(t *testing.T) {
	dir := t.TempDir()
	ks := rotatedVideo(t, dir, []cenctest.Group{{Protected: true, IVSize: 16, KID: kid(0x60)}})
	p := Inspect(decryptView(vodView(t, dir, "c"), ks), sel("v"))
	if p.Eligible || !hasCode(p.Reasons, CodeMissingKey) || !strings.Contains(p.Reasons[0].Detail, cenc.KID(kid(0x60)).String()) {
		t.Fatalf("reasons = %+v", p.Reasons)
	}
}

// Pass 1 of the muxer reads only boxes, so the source parses ciphertext
// without a key: only a pass that needs the samples decrypts. Inspect looks
// up keys to judge the inits; building and planning the tracks does not.
func TestExportDecryptsOnlyWhenPayloadIsNeeded(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, "c", "p", "cenc", videoRep)
	ks := fixtureKeys(t)
	var lookups atomic.Int32
	v := decryptView(vodView(t, dir, "c"), ks)
	v.Keys = func(kid cenc.KID) ([16]byte, bool) {
		lookups.Add(1)
		return ks.Lookup(kid)
	}
	p := Inspect(v, sel("v"))
	if !p.Eligible {
		t.Fatalf("reasons = %+v", p.Reasons)
	}
	lookups.Store(0)
	trs, err := p.Tracks()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mp4mux.Plan(context.Background(), trs); err != nil {
		t.Fatalf("planning must not need a key: %v", err)
	}
	if n := lookups.Load(); n != 0 {
		t.Fatalf("building and planning the tracks looked up %d keys, want none", n)
	}
	if _, err := trs[0].Read(context.Background(), 0, true); err != nil {
		t.Fatal(err)
	}
	if lookups.Load() == 0 {
		t.Fatal("a payload read did not look up a key")
	}
}

// Two Periods whose inits differ only in protection (another KID) describe
// the same samples once decrypted, so they are one stsd, not a codec change.
func TestInspectInitsDifferingOnlyInProtection(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, "c", "p", "cenc", videoRep)
	seed(t, dir, "c", "q", "cenc", videoRep)
	ip := loc(dir, "c", "q", videoRep).InitPath()
	b, _ := os.ReadFile(ip)
	// tenc's IV size (0x10) precedes the KID; the pssh holds the KID again,
	// but only tenc's matters here.
	at := bytes.Index(b, bytes.Repeat([]byte{0x10}, 17))
	if at < 0 {
		t.Fatal("the init has no tenc KID to change")
	}
	copy(b[at+1:], bytes.Repeat([]byte{0x11}, 16))
	if err := os.WriteFile(ip, b, 0o644); err != nil {
		t.Fatal(err)
	}
	ks := fixtureKeys(t)
	ks[cenc.KID(kid(0x11))] = [16]byte{1}
	v := decryptView(vodView(t, dir, "c"), ks)
	v.DocOrder = []string{"p", "q"}
	if p := Inspect(v, sel("v")); !p.Eligible {
		t.Fatalf("reasons = %+v", p.Reasons)
	}
}
