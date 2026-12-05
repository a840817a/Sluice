package dashdecrypt

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/cenc"
	"github.com/a840817a/sluice/internal/cenc/cenctest"
	"github.com/a840817a/sluice/internal/queue"
	"github.com/a840817a/sluice/internal/store"
)

const fixtures = "../../testdata/cenc"

const (
	videoKey = "10101010101010101010101010101010:00112233445566778899aabbccddeeff"
	audioKey = "20202020202020202020202020202020:ffeeddccbbaa99887766554433221100"
	videoKID = "10101010101010101010101010101010"
	audioKID = "20202020202020202020202020202020"
)

func readFixture(t *testing.T, parts ...string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(append([]string{fixtures}, parts...)...))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func keySet(t *testing.T, keys ...string) cenc.KeySet {
	t.Helper()
	ks := cenc.KeySet{}
	for _, s := range keys {
		k, err := cenc.ParseKey(s)
		if err != nil {
			t.Fatal(err)
		}
		ks[k.KID] = k.Value
	}
	return ks
}

// withScheme returns init with the scheme in its schm box replaced.
func withScheme(t *testing.T, init []byte, scheme string) []byte {
	t.Helper()
	i := bytes.Index(init, []byte("schm"))
	if i < 0 {
		t.Fatal("init has no schm box")
	}
	out := slices.Clone(init)
	copy(out[i+8:i+12], scheme)
	return out
}

func task(reps ...string) *queue.SegmentTask {
	t := &queue.SegmentTask{ChannelID: "c", PeriodID: "p0", ASID: "0", RepID: reps[0], MediaType: "video"}
	for _, r := range reps {
		t.ASInits = append(t.ASInits, queue.InitRef{RepID: r, InitURL: "http://origin/" + r})
	}
	return t
}

func isClear(t *testing.T, init []byte) bool {
	t.Helper()
	tps, err := cenc.ReadInitProtection(init)
	if err != nil {
		t.Fatalf("read returned init: %v", err)
	}
	return tps == nil
}

// The decision for a new AdaptationSet: decrypted only when every
// representation is encrypted with a supported scheme under a held key.
func TestDecideInitNewAdaptationSet(t *testing.T) {
	defer func(d time.Duration) { siblingBackoff = d }(siblingBackoff)
	siblingBackoff = time.Millisecond
	video := readFixture(t, "cenc", "video", "avc1", "init.mp4")
	audio := readFixture(t, "cenc", "audio", "und", "mp4a.40.2", "init.mp4")
	cbcsVideo := readFixture(t, "cbcs", "video", "avc1", "init.mp4")
	clearVideo := readFixture(t, "clear", "video", "avc1", "init.mp4")
	cens := withScheme(t, video, "cens")
	rotating := rotationInit(t, video, rotKID)

	// The AdaptationSet's representations are "r0" (whose init is being
	// prepared) and, where siblings is set, "r1".
	cases := []struct {
		name      string
		own       []byte
		sibling   []byte // nil: a single-representation AdaptationSet
		keys      []string
		fetchErr  bool
		decrypted bool
		kind      string // the warning recorded, if any
		kids      []string
	}{
		{name: "one rep, key held", own: video, keys: []string{videoKey}, decrypted: true},
		{name: "cbcs, key held", own: cbcsVideo, keys: []string{videoKey}, decrypted: true},
		{name: "two reps, both keys", own: video, sibling: audio, keys: []string{videoKey, audioKey}, decrypted: true},
		{name: "one rep, no key", own: video, keys: []string{audioKey}, kind: KindMissingKey, kids: []string{videoKID}},
		{name: "sibling's key missing", own: video, sibling: audio, keys: []string{videoKey},
			kind: KindMissingKey, kids: []string{audioKID}},
		{name: "own key missing", own: video, sibling: audio, keys: []string{audioKey},
			kind: KindMissingKey, kids: []string{videoKID}},
		{name: "unsupported scheme", own: cens, keys: []string{videoKey}, kind: KindUnsupportedScheme},
		{name: "sibling with unsupported scheme", own: video, sibling: withScheme(t, audio, "cbc1"),
			keys: []string{videoKey, audioKey}, kind: KindUnsupportedScheme},
		{name: "malformed init", own: video[:40], keys: []string{videoKey}, kind: KindMalformed},
		{name: "sibling unavailable", own: video, sibling: audio, fetchErr: true, keys: []string{videoKey, audioKey},
			kind: KindMalformed},
		{name: "clear", own: clearVideo, keys: []string{videoKey}},
		{name: "seig groups, every key", own: rotating, keys: []string{videoKey, rotKey}, decrypted: true},
		{name: "seig group's key missing", own: rotating, keys: []string{videoKey},
			kind: KindMissingKey, kids: []string{rotKIDHex}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			r := newRegistry(dir, "c", keySet(t, tc.keys...))
			tk := task("r0")
			if tc.sibling != nil {
				tk = task("r0", "r1")
			}
			fetches := 0
			fetch := func(ctx context.Context, ref queue.InitRef) ([]byte, error) {
				fetches++
				if ref.RepID != "r1" {
					t.Errorf("fetched %q, want only the sibling r1", ref.RepID)
				}
				if tc.fetchErr {
					return nil, errors.New("origin down")
				}
				return tc.sibling, nil
			}
			gen := r.generation.Load()
			got, err := r.prepareInit(context.Background(), tk, tc.own, false, fetch)
			if err != nil {
				t.Fatalf("prepareInit: %v", err)
			}
			as := ASKey{PeriodID: "p0", ASID: "0"}
			statePath := filepath.Join(store.RepLocation{DataDir: dir, ChannelID: "c", PeriodID: "p0", MediaType: "video", ASID: "0", RepID: "r0"}.ASDir(), StateFileName)
			_, statErr := os.Stat(statePath)

			if r.isDecrypted(as) != tc.decrypted || (statErr == nil) != tc.decrypted {
				t.Fatalf("decrypted = %v with state file %v, want %v", r.isDecrypted(as), statErr == nil, tc.decrypted)
			}
			if tc.decrypted {
				if !isClear(t, got) {
					t.Error("a decrypted AdaptationSet got an encrypted init")
				}
				if r.generation.Load() == gen {
					t.Error("generation did not change when the AdaptationSet was decrypted")
				}
				if _, _, ok := r.Lookup(as, "r0"); !ok {
					t.Error("Lookup finds no key for the decrypted representation")
				}
				state, _ := os.ReadFile(statePath)
				for _, k := range tc.keys {
					if _, v, _ := strings.Cut(k, ":"); strings.Contains(string(state), v) {
						t.Errorf("%s holds a key value", StateFileName)
					}
				}
			} else {
				if !bytes.Equal(got, tc.own) {
					t.Error("a kept AdaptationSet's init was changed")
				}
				if _, _, ok := r.Lookup(as, "r0"); ok {
					t.Error("Lookup decrypts media of a kept AdaptationSet")
				}
			}
			var kinds []Warning
			for _, w := range r.Warnings(nil, true) {
				if w.Kind != KindKeyUnmatched {
					kinds = append(kinds, w)
				}
			}
			switch {
			case tc.kind == "" && len(kinds) > 0:
				t.Errorf("warnings = %+v, want none", kinds)
			case tc.kind != "" && (len(kinds) != 1 || kinds[0].Kind != tc.kind || kinds[0].AdaptationSet != "0" || kinds[0].Period != "p0"):
				t.Errorf("warnings = %+v, want one %s for p0/0", kinds, tc.kind)
			case tc.kids != nil && !slices.Equal(kinds[0].KIDs, tc.kids):
				t.Errorf("warning KIDs = %v, want %v", kinds[0].KIDs, tc.kids)
			}
			if tc.sibling == nil && fetches > 0 {
				t.Errorf("fetched %d sibling inits for a single-representation AdaptationSet", fetches)
			}

			// Whatever was decided holds for the next representation.
			if tc.sibling != nil && !tc.fetchErr {
				next := task("r1", "r0")
				got, err := r.prepareInit(context.Background(), next, tc.sibling, false, func(context.Context, queue.InitRef) ([]byte, error) {
					t.Error("a decided AdaptationSet fetched again")
					return nil, errors.New("unexpected")
				})
				if err != nil {
					t.Fatalf("second representation: %v", err)
				}
				if tc.decrypted && !isClear(t, got) {
					t.Error("second representation of a decrypted AdaptationSet got an encrypted init")
				}
				if !tc.decrypted && !bytes.Equal(got, tc.sibling) {
					t.Error("second representation of a kept AdaptationSet got a changed init")
				}
			}
		})
	}
}

// An AdaptationSet that already stores files, or that the index already
// holds media of, is kept as stored even when every key is held, so it never
// mixes ciphertext and clear media.
func TestDecideInitKeepsAdaptationSetWithStoredMedia(t *testing.T) {
	video := readFixture(t, "cenc", "video", "avc1", "init.mp4")
	for _, tc := range []struct {
		name  string
		held  bool
		files bool
	}{
		{name: "index holds media", held: true},
		{name: "a representation directory holds a segment", files: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.files {
				loc := store.RepLocation{DataDir: dir, ChannelID: "c", PeriodID: "p0", MediaType: "video", ASID: "0", RepID: "other"}
				if err := store.Write(loc.SegmentPath(1, store.ExtFMP4), []byte("ciphertext")); err != nil {
					t.Fatal(err)
				}
			}
			r := newRegistry(dir, "c", keySet(t, videoKey))
			got, err := r.prepareInit(context.Background(), task("r0"), video, tc.held, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, video) || r.isDecrypted(ASKey{"p0", "0"}) {
				t.Error("an AdaptationSet with stored media was decrypted")
			}
		})
	}
}

// A representation that joins a decrypted AdaptationSet later is decrypted
// when its key is held, and refused otherwise. A refusal changes the
// generation, is recorded on disk so a restart still knows it, and ends,
// with its missing_key warning, once an init of the representation is
// accepted.
func TestDecideInitNewRepresentationOfDecryptedAdaptationSet(t *testing.T) {
	video := readFixture(t, "cenc", "video", "avc1", "init.mp4")
	audio := readFixture(t, "cenc", "audio", "und", "mp4a.40.2", "init.mp4")
	dir := t.TempDir()
	as := ASKey{"p0", "0"}
	r := newRegistry(dir, "c", keySet(t, videoKey))
	clearVideo, err := r.prepareInit(context.Background(), task("r0"), video, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Stored as ingest would, so load finds the AdaptationSet.
	loc := store.RepLocation{DataDir: dir, ChannelID: "c", PeriodID: "p0", MediaType: "video", ASID: "0", RepID: "r0"}
	if err := store.Write(loc.InitPath(), clearVideo); err != nil {
		t.Fatal(err)
	}
	gen := r.generation.Load()
	if _, err := r.prepareInit(context.Background(), task("r1"), audio, false, nil); err == nil {
		t.Fatal("a representation without a key joined a decrypted AdaptationSet")
	}
	if _, _, ok := r.Lookup(as, "r1"); ok {
		t.Error("the refused representation is looked up as decrypted")
	}
	if !r.isRefused(as, "r1") || r.isRefused(as, "r0") {
		t.Error("isRefused does not report exactly the refused representation")
	}
	if r.generation.Load() == gen {
		t.Error("a refusal did not change the generation")
	}
	if ws := r.Warnings(nil, true); len(ws) != 1 || ws[0].Kind != KindMissingKey || !slices.Equal(ws[0].KIDs, []string{audioKID}) {
		t.Errorf("warnings = %+v, want missing_key for the audio KID", ws)
	}
	restarted := newRegistry(dir, "c", keySet(t, videoKey))
	if err := restarted.load(); err != nil {
		t.Fatal(err)
	}
	if !restarted.isRefused(as, "r1") {
		t.Error("a restart forgot the refusal")
	}

	epoch := r.KeyEpoch()
	if got := reoffered(r, mustKey(t, audioKey)); !slices.Equal(got, []string{queue.RepKey("c", as.PeriodID, as.ASID, "r1")}) {
		t.Errorf("AddKeys reoffered %v, want r1", got)
	}
	if r.KeyEpoch() == epoch {
		t.Error("AddKeys did not change the key epoch")
	}
	gen = r.generation.Load()
	got, err := r.prepareInit(context.Background(), task("r1"), audio, false, nil)
	if err != nil {
		t.Fatalf("with its key: %v", err)
	}
	if !isClear(t, got) {
		t.Error("the joining representation's init is still encrypted")
	}
	if _, _, ok := r.Lookup(as, "r1"); !ok {
		t.Error("the joining representation is not decrypted")
	}
	if r.isRefused(as, "r1") || r.generation.Load() == gen {
		t.Error("accepting the refused representation did not end its refusal")
	}
	if ws := r.Warnings(nil, true); len(ws) != 0 {
		t.Errorf("warnings once accepted = %+v, want none", ws)
	}
	restarted = newRegistry(dir, "c", keySet(t, videoKey, audioKey))
	if err := restarted.load(); err != nil {
		t.Fatal(err)
	}
	if restarted.isRefused(as, "r1") {
		t.Error("a restart brought back an ended refusal")
	}
}

func mustKey(t *testing.T, s string) cenc.Key {
	t.Helper()
	k, err := cenc.ParseKey(s)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// load reads back decrypt.json, clears an init a crash left encrypted, and
// reports an encrypted AdaptationSet stored without one.
func TestLoadRestoresDecisions(t *testing.T) {
	dir := t.TempDir()
	video := readFixture(t, "cenc", "video", "avc1", "init.mp4")
	audio := readFixture(t, "cenc", "audio", "und", "mp4a.40.2", "init.mp4")
	keys := keySet(t, videoKey)

	first := newRegistry(dir, "c", keys)
	if _, err := first.prepareInit(context.Background(), task("v0"), video, false, nil); err != nil {
		t.Fatal(err)
	}
	// The crash: decrypt.json is written, the clear init is not.
	videoLoc := store.RepLocation{DataDir: dir, ChannelID: "c", PeriodID: "p0", MediaType: "video", ASID: "0", RepID: "v0"}
	if err := store.Write(videoLoc.InitPath(), video); err != nil {
		t.Fatal(err)
	}
	// An audio AdaptationSet stored encrypted: no key for it.
	audioLoc := store.RepLocation{DataDir: dir, ChannelID: "c", PeriodID: "p0", MediaType: "audio", ASID: "1", RepID: "a0"}
	if err := store.Write(audioLoc.InitPath(), audio); err != nil {
		t.Fatal(err)
	}

	r := newRegistry(dir, "c", keys)
	gen := r.generation.Load()
	if err := r.load(); err != nil {
		t.Fatal(err)
	}
	if r.generation.Load() == gen {
		t.Error("load did not change the generation")
	}
	if !r.isDecrypted(ASKey{"p0", "0"}) {
		t.Fatal("decrypted AdaptationSet not restored")
	}
	tp, _, ok := r.Lookup(ASKey{"p0", "0"}, "v0")
	if !ok || tp.KID.String() != videoKID {
		t.Errorf("Lookup = %+v, %v; want the video track", tp, ok)
	}
	if onDisk, _ := os.ReadFile(videoLoc.InitPath()); !isClear(t, onDisk) {
		t.Error("load left the decrypted AdaptationSet's init encrypted")
	}
	if r.isDecrypted(ASKey{"p0", "1"}) {
		t.Error("the audio AdaptationSet is decrypted")
	}
	if onDisk, _ := os.ReadFile(audioLoc.InitPath()); !bytes.Equal(onDisk, audio) {
		t.Error("load changed a kept AdaptationSet's init")
	}
	ws := r.Warnings(nil, true)
	if len(ws) != 1 || ws[0].Kind != KindMissingKey || ws[0].AdaptationSet != "1" || !slices.Equal(ws[0].KIDs, []string{audioKID}) {
		t.Errorf("warnings = %+v, want missing_key for the audio AdaptationSet", ws)
	}
	// A later representation of the kept AdaptationSet stays encrypted even
	// once the key is known.
	r.AddKeys([]cenc.Key{mustKey(t, audioKey)}, nil)
	next := &queue.SegmentTask{ChannelID: "c", PeriodID: "p0", ASID: "1", RepID: "a1", MediaType: "audio"}
	if got, err := r.prepareInit(context.Background(), next, audio, false, nil); err != nil || !bytes.Equal(got, audio) {
		t.Errorf("new representation of a kept AdaptationSet: err %v, init changed %v", err, !bytes.Equal(got, audio))
	}
}

// rotKey's KID appears only in seig sample groups.
const (
	rotKey    = "40404040404040404040404040404040:404142434445464748494a4b4c4d4e4f"
	rotKIDHex = "40404040404040404040404040404040"
)

var rotKID = cenc.KID{0x40, 0x40, 0x40, 0x40, 0x40, 0x40, 0x40, 0x40, 0x40, 0x40, 0x40, 0x40, 0x40, 0x40, 0x40, 0x40}

// rotationInit is init with an seig sample group in its stbl whose one entry
// protects samples under kid.
func rotationInit(t *testing.T, init []byte, kid cenc.KID) []byte {
	t.Helper()
	out, err := cenctest.Insert(init, []string{"moov", "trak", "mdia", "minf", "stbl"},
		cenctest.Sgpd([]cenctest.Group{{Protected: true, IVSize: 8, KID: kid}}))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// rotated returns the clear segment file of fixture rep (variant "clear")
// encrypted with every sample in the fragment's own seig group under
// rotation's KID, and the samples outside it under tenc's KID def.
func rotated(t *testing.T, rep []string, file string, def cenc.Key, rotation cenc.Key) []byte {
	t.Helper()
	clear := readFixture(t, append(append([]string{"clear"}, rep...), file)...)
	i := bytes.Index(clear, []byte("trun"))
	if i < 0 {
		t.Fatal("segment has no trun")
	}
	index := make([]uint32, binary.BigEndian.Uint32(clear[i+8:]))
	for n := range index {
		index[n] = cenctest.LocalBase + 1
	}
	seg, err := cenctest.Rotate(clear, cenctest.Rotation{
		Default: cenctest.Group{Protected: true, IVSize: 16, KID: def.KID},
		Local:   []cenctest.Group{{Protected: true, IVSize: 8, KID: rotation.KID}},
		Index:   index,
		Keys:    map[[16]byte][16]byte{def.KID: def.Value, rotation.KID: rotation.Value},
	})
	if err != nil {
		t.Fatal(err)
	}
	return seg
}

var videoRep = []string{"video", "avc1"}

// missingKey's KID appears only in seig sample groups, and no registry
// holds it at first.
const missingKey = "50505050505050505050505050505050:505152535455565758595a5b5c5d5e5f"

// segTask is segment n of representation v0 of the video AdaptationSet of
// period p0.
func segTask(n uint64) *queue.SegmentTask {
	t := task("v0")
	t.SegNo = n
	return t
}

func decryptedVideo(t *testing.T, dir string, keys ...string) *Registry {
	t.Helper()
	r := newRegistry(dir, "c", keySet(t, keys...))
	if _, err := r.prepareInit(context.Background(), task("v0"), readFixture(t, "cenc", "video", "avc1", "init.mp4"), false, nil); err != nil {
		t.Fatal(err)
	}
	return r
}

func warningOf(ws []Warning, kind string) (Warning, bool) {
	for _, w := range ws {
		if w.Kind == kind {
			return w, true
		}
	}
	return Warning{}, false
}

// A segment whose samples rotate to a KID without a key is withheld: the
// KID joins the AdaptationSet's missing_key warning and the representation
// is retriable for that KID's key, and for no other. Once the key is added
// the KID leaves the warning at once, though the segment stays recorded,
// even after it decrypts with the key, until refetched says a VOD holds it.
func TestSegmentRotationToMissingKey(t *testing.T) {
	r := decryptedVideo(t, t.TempDir(), videoKey, rotKey)
	as := ASKey{"p0", "0"}
	video, missing := mustKey(t, videoKey), mustKey(t, missingKey)
	v0 := []string{queue.RepKey("c", as.PeriodID, as.ASID, "v0")}

	seg := rotated(t, videoRep, "seg-1.m4s", video, missing)
	err := r.DecryptSegment(segTask(7), seg)
	if mk := (*cenc.MissingKeyError)(nil); !errors.As(err, &mk) {
		t.Fatalf("DecryptSegment = %v, want a MissingKeyError", err)
	}
	w, ok := warningOf(r.Warnings(nil, true), KindMissingKey)
	if !ok || !slices.Equal(w.KIDs, []string{missing.KID.String()}) || !strings.Contains(w.Message, "v0") {
		t.Fatalf("warnings = %+v, want missing_key for %s naming v0", r.Warnings(nil, true), missing.KID)
	}
	if got := reoffered(r, mustKey(t, rotKey), video); len(got) != 0 {
		t.Errorf("keys for other KIDs reoffered %v, want none", got)
	}
	if !r.isDecrypted(as) {
		t.Error("a withheld segment undid the decision")
	}

	if got := reoffered(r, missing); !slices.Equal(got, v0) {
		t.Errorf("AddKeys(missing) reoffered %v, want v0", got)
	}
	if _, ok := warningOf(r.Warnings(nil, true), KindMissingKey); ok {
		t.Errorf("warnings = %+v, want no missing_key once its key is held", r.Warnings(nil, true))
	}
	if got := reoffered(r, missing); !slices.Equal(got, v0) {
		t.Errorf("AddKeys(missing) again reoffered %v, want v0 until a segment decrypts", got)
	}
	seg = rotated(t, videoRep, "seg-1.m4s", video, missing)
	if err := r.DecryptSegment(segTask(7), seg); err != nil {
		t.Fatalf("with the key: %v", err)
	}
	if !bytes.Equal(mdat(t, seg), mdat(t, readFixture(t, "clear", "video", "avc1", "seg-1.m4s"))) {
		t.Error("decrypted samples differ from the clear fixture's")
	}
	if got := segNos(r.planRefetch(nil)); !slices.Equal(got, []uint64{7}) {
		t.Errorf("planRefetch %v after the segment decrypted, want 7: only refetched ends it", got)
	}
	r.refetched(r.planRefetch(nil))
	if got := reoffered(r, missing); len(got) != 0 {
		t.Errorf("reoffered %v, want none once refetched", got)
	}
}

// segNos lists the segment numbers of tasks.
func segNos(tasks []*queue.SegmentTask) []uint64 {
	var out []uint64
	for _, t := range tasks {
		out = append(out, t.SegNo)
	}
	return out
}

// Each withheld segment is recorded with what rebuilds its request and the
// KIDs it lacks, once however often it is withheld. planRefetch lists those
// whose KIDs are all held, as tasks of the representation's location, and
// refetched removes exactly the ones given, dropping the representation's
// KIDs with its last segment.
func TestWithheldRecordsEachSegment(t *testing.T) {
	dir := t.TempDir()
	r := decryptedVideo(t, dir, videoKey)
	video, missing := mustKey(t, videoKey), mustKey(t, missingKey)
	withhold := func(task *queue.SegmentTask) {
		t.Helper()
		if err := r.DecryptSegment(task, rotated(t, videoRep, "seg-1.m4s", video, missing)); err == nil {
			t.Fatal("decrypted without the key")
		}
	}
	timed := segTask(4)
	timed.Time, timed.Duration, timed.Timescale = 36864, 12288, 12288
	ranged := segTask(9)
	ranged.RangeStart, ranged.RangeEnd, ranged.InitRangeStart, ranged.InitRangeEnd = 1000, 1999, 0, 799
	// Stored as ingest would, so load finds the AdaptationSet.
	loc := store.RepLocation{DataDir: dir, ChannelID: "c", PeriodID: "p0", MediaType: "video", ASID: "0", RepID: "v0"}
	if err := store.Write(loc.InitPath(), readFixture(t, "cenc", "video", "avc1", "init.mp4")); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(loc.ASDir(), StateFileName)
	withhold(timed)
	withhold(ranged)
	// The record is written by Flush, not on ingest's path.
	if raw, _ := os.ReadFile(statePath); bytes.Contains(raw, []byte("withheld")) {
		t.Errorf("%s written before Flush:\n%s", StateFileName, raw)
	}
	r.Flush()
	before, err := os.ReadFile(statePath)
	if err != nil || !bytes.Contains(before, []byte(`"number":9`)) {
		t.Fatalf("%s after Flush: %v\n%s", StateFileName, err, before)
	}
	withhold(segTask(4))
	if len(r.dirty) != 0 {
		t.Errorf("withholding segment 4 again left %v to write", r.dirty)
	}

	if got := r.planRefetch(nil); len(got) != 0 {
		t.Fatalf("planRefetch %v before the key, want none", segNos(got))
	}
	r.AddKeys([]cenc.Key{mustKey(t, rotKey)}, nil)
	if got := r.planRefetch(nil); len(got) != 0 {
		t.Fatalf("planRefetch %v after an unrelated key, want none", segNos(got))
	}
	r.AddKeys([]cenc.Key{missing}, nil)
	got := r.planRefetch(nil)
	if len(got) != 2 {
		t.Fatalf("planRefetch %v, want 4 and 9", segNos(got))
	}
	if g := got[0]; g.SegNo != 4 || g.Time != 36864 || g.Duration != 12288 || g.Timescale != 12288 || g.RepID != "v0" || g.PeriodID != "p0" ||
		g.ASID != "0" || g.MediaType != "video" || g.ChannelID != "c" || !g.Deadline.IsZero() {
		t.Errorf("segment 4 = %+v", g)
	}
	if g := got[1]; g.SegNo != 9 || g.RangeStart != 1000 || g.RangeEnd != 1999 || g.InitRangeEnd != 799 {
		t.Errorf("segment 9 = %+v", g)
	}

	r.refetched(got[:1])
	if left := segNos(r.planRefetch(nil)); !slices.Equal(left, []uint64{9}) {
		t.Errorf("after refetched(4): planRefetch %v, want 9", left)
	}
	if left := segNos(loadedRegistry(t, dir, videoKey, missingKey).planRefetch(nil)); !slices.Equal(left, []uint64{9}) {
		t.Errorf("load after refetched(4): planRefetch %v, want 9", left)
	}
	r.refetched(got[1:])
	if raw, _ := os.ReadFile(statePath); bytes.Contains(raw, []byte("withheld")) || bytes.Contains(raw, []byte(missing.KID.String())) {
		t.Errorf("%s still records a withheld segment:\n%s", StateFileName, raw)
	}
}

// A segment dropped because its representation's init was refused for want
// of a key is withheld for that key, and so fetched once it is held; one
// dropped for any other init failure is not recorded.
func TestSegmentAbandonedForARefusalIsWithheld(t *testing.T) {
	audio := readFixture(t, "cenc", "audio", "und", "mp4a.40.2", "init.mp4")
	r := decryptedVideo(t, t.TempDir(), videoKey)
	r1 := task("r1")
	r1.SegNo = 5
	_, err := r.prepareInit(context.Background(), r1, audio, false, nil)
	if refused := (*RefusedError)(nil); !errors.As(err, &refused) || !slices.Equal(refused.KIDs, []cenc.KID{mustKey(t, audioKey).KID}) {
		t.Fatalf("prepareInit = %v, want a RefusedError for the audio KID", err)
	}
	r.SegmentAbandoned(r1, nil, fmt.Errorf("init unavailable after 3 attempts: %w", err))
	other := task("r1")
	other.SegNo = 6
	r.SegmentAbandoned(other, nil, errors.New("init unavailable: 404"))
	if ws := r.Warnings(nil, true); len(ws) != 1 || strings.Contains(ws[0].Message, "withheld") {
		t.Errorf("warnings = %+v, want one missing_key naming r1 as refused only", ws)
	}

	r.AddKeys([]cenc.Key{mustKey(t, audioKey)}, nil)
	got := r.planRefetch(nil)
	if len(got) != 1 || got[0].RepID != "r1" || got[0].SegNo != 5 {
		t.Errorf("planRefetch = %+v, want r1 segment 5", got)
	}
}

// key_unmatched lists a key used only by segments' own seig sample groups,
// with a message that says so, until a segment decrypts with it.
func TestKeyUnmatchedClearsWhenASegmentUsesTheKey(t *testing.T) {
	r := decryptedVideo(t, t.TempDir(), videoKey, rotKey)
	w, ok := warningOf(r.Warnings(nil, true), KindKeyUnmatched)
	if !ok || !slices.Equal(w.KIDs, []string{rotKIDHex}) {
		t.Fatalf("warnings = %+v, want key_unmatched for the rotation key", r.Warnings(nil, true))
	}
	if w.Message != "no init or segment seen so far uses these keys" {
		t.Errorf("key_unmatched message = %q", w.Message)
	}
	seg := rotated(t, videoRep, "seg-1.m4s", mustKey(t, videoKey), mustKey(t, rotKey))
	if err := r.DecryptSegment(segTask(1), seg); err != nil {
		t.Fatal(err)
	}
	if ws := r.Warnings(nil, true); len(ws) != 0 {
		t.Errorf("warnings = %+v, want none once a segment used the key", ws)
	}
}

// The withheld KIDs are kept in decrypt.json, without a key: a restart
// reports the missing_key warning again and still knows what to retry, and
// one restarted with the key held reports nothing but still lists the
// segment as refetchable, until refetched clears it on disk too.
func TestWithheldSurvivesLoad(t *testing.T) {
	dir := t.TempDir()
	r := decryptedVideo(t, dir, videoKey)
	// Stored as ingest would, so load finds the AdaptationSet.
	loc := store.RepLocation{DataDir: dir, ChannelID: "c", PeriodID: "p0", MediaType: "video", ASID: "0", RepID: "v0"}
	if err := store.Write(loc.InitPath(), readFixture(t, "cenc", "video", "avc1", "init.mp4")); err != nil {
		t.Fatal(err)
	}
	video, missing := mustKey(t, videoKey), mustKey(t, missingKey)
	if err := r.DecryptSegment(segTask(3), rotated(t, videoRep, "seg-1.m4s", video, missing)); err == nil {
		t.Fatal("decrypted without the key")
	}
	r.Flush()
	raw, err := os.ReadFile(filepath.Join(loc.ASDir(), StateFileName))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("505152535455565758595a5b5c5d5e5f")) || bytes.Contains(raw, []byte("00112233445566778899aabbccddeeff")) {
		t.Errorf("%s holds a key:\n%s", StateFileName, raw)
	}

	restarted := loadedRegistry(t, dir, videoKey)
	w, ok := warningOf(restarted.Warnings(nil, true), KindMissingKey)
	if !ok || w.AdaptationSet != "0" || !slices.Equal(w.KIDs, []string{missing.KID.String()}) {
		t.Errorf("after load: warnings %+v, want missing_key for %s", restarted.Warnings(nil, true), missing.KID)
	}
	if got := reoffered(restarted, missing); !slices.Equal(got, []string{queue.RepKey("c", "p0", "0", "v0")}) {
		t.Errorf("after load: AddKeys(missing) reoffered %v, want v0", got)
	}

	withKey := loadedRegistry(t, dir, videoKey, missingKey)
	if ws := withKey.Warnings(nil, true); len(ws) != 0 {
		t.Errorf("load with the key held: warnings %+v, want none", ws)
	}
	got := withKey.planRefetch(nil)
	if len(got) != 1 || got[0].SegNo != 3 || got[0].MediaType != "video" || got[0].RepID != "v0" {
		t.Fatalf("load with the key held: planRefetch %+v, want video v0 segment 3", got)
	}
	withKey.refetched(got)
	if got := withKey.planRefetch(nil); len(got) != 0 {
		t.Errorf("after refetched: planRefetch %v, want none", segNos(got))
	}
	if got := loadedRegistry(t, dir, videoKey, missingKey).planRefetch(nil); len(got) != 0 {
		t.Errorf("load after refetched: planRefetch %v, want none", segNos(got))
	}
}

// The missing_key warning of a decrypted AdaptationSet lists a KID while a
// refused representation or withheld segments still lack its key, whichever
// came first, and accepting the refused representation keeps what the
// withheld segments lack.
func TestMissingKeyWarningTracksEachSource(t *testing.T) {
	audio := readFixture(t, "cenc", "audio", "und", "mp4a.40.2", "init.mp4")
	video, missing := mustKey(t, videoKey), mustKey(t, missingKey)
	as := ASKey{"p0", "0"}
	kids := func(r *Registry) []string {
		w, _ := warningOf(r.Warnings(nil, true), KindMissingKey)
		return w.KIDs
	}
	both := []string{audioKID, missing.KID.String()}

	for _, withheldFirst := range []bool{true, false} {
		r := decryptedVideo(t, t.TempDir(), videoKey)
		withhold := func() {
			if err := r.DecryptSegment(segTask(3), rotated(t, videoRep, "seg-1.m4s", video, missing)); err == nil {
				t.Fatal("decrypted without the key")
			}
		}
		refuse := func() {
			if _, err := r.prepareInit(context.Background(), task("r1"), audio, false, nil); err == nil {
				t.Fatal("r1 joined without its key")
			}
		}
		if withheldFirst {
			withhold()
			refuse()
		} else {
			refuse()
			withhold()
		}
		if got := kids(r); !slices.Equal(got, both) {
			t.Fatalf("withheld first %v: missing_key KIDs = %v, want %v", withheldFirst, got, both)
		}

		if got := reoffered(r, mustKey(t, audioKey)); !slices.Equal(got, []string{queue.RepKey("c", as.PeriodID, as.ASID, "r1")}) {
			t.Errorf("AddKeys(audio) reoffered %v, want r1 only", got)
		}
		if _, err := r.prepareInit(context.Background(), task("r1"), audio, false, nil); err != nil {
			t.Fatalf("r1 with its key: %v", err)
		}
		if got := kids(r); !slices.Equal(got, []string{missing.KID.String()}) {
			t.Errorf("withheld first %v: after r1 joined, missing_key KIDs = %v, want the withheld KID", withheldFirst, got)
		}
	}
}

// A representation refused for want of a key is retriable for that key
// only, before and after a restart: decrypt.json keeps the KIDs it was
// refused for, though no key, so a restart also lists them in the
// missing_key warning.
func TestRefusalSurvivesLoad(t *testing.T) {
	dir := t.TempDir()
	r := decryptedVideo(t, dir, videoKey)
	loc := store.RepLocation{DataDir: dir, ChannelID: "c", PeriodID: "p0", MediaType: "video", ASID: "0", RepID: "v0"}
	if err := store.Write(loc.InitPath(), readFixture(t, "cenc", "video", "avc1", "init.mp4")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.prepareInit(context.Background(), task("r1"), readFixture(t, "cenc", "audio", "und", "mp4a.40.2", "init.mp4"), false, nil); err == nil {
		t.Fatal("r1 joined without its key")
	}
	r1 := []string{queue.RepKey("c", "p0", "0", "r1")}
	other, audio := mustKey(t, missingKey), mustKey(t, audioKey)
	statePath := filepath.Join(loc.ASDir(), StateFileName)
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("ffeeddccbbaa99887766554433221100")) || bytes.Contains(raw, []byte("00112233445566778899aabbccddeeff")) {
		t.Errorf("%s holds a key:\n%s", StateFileName, raw)
	}

	restarted := loadedRegistry(t, dir, videoKey)
	w, ok := warningOf(restarted.Warnings(nil, true), KindMissingKey)
	if !ok || !slices.Equal(w.KIDs, []string{audioKID}) || !strings.Contains(w.Message, "r1") {
		t.Errorf("after load: warnings %+v, want missing_key for %s naming r1", restarted.Warnings(nil, true), audioKID)
	}
	if got := reoffered(restarted, other); len(got) != 0 {
		t.Errorf("after load: AddKeys(unrelated) reoffered %v, want none", got)
	}
	if got := reoffered(restarted, audio); !slices.Equal(got, r1) {
		t.Errorf("after load: AddKeys(audio) reoffered %v, want r1", got)
	}
}

// key_unmatched names a key no init uses, once an init has been read.
func TestWarningsKeyUnmatched(t *testing.T) {
	const unused = "30303030303030303030303030303030:0123456789abcdef0123456789abcdef"
	r := newRegistry(t.TempDir(), "c", keySet(t, videoKey, unused))
	if ws := r.Warnings(nil, true); len(ws) != 0 {
		t.Errorf("before any init: %+v, want none", ws)
	}
	if _, err := r.prepareInit(context.Background(), task("r0"), readFixture(t, "cenc", "video", "avc1", "init.mp4"), false, nil); err != nil {
		t.Fatal(err)
	}
	ws := r.Warnings(nil, true)
	if len(ws) != 1 || ws[0].Kind != KindKeyUnmatched || !slices.Equal(ws[0].KIDs, []string{"30303030303030303030303030303030"}) {
		t.Errorf("warnings = %+v, want key_unmatched for the unused key only", ws)
	}
	for _, w := range ws {
		if strings.Contains(w.Message, "0123456789abcdef") {
			t.Errorf("warning holds a key value: %+v", w)
		}
	}
}

// The missing_key warning of an AdaptationSet kept as ciphertext lists the
// KIDs its inits need that have no key held now: a key added later leaves
// it at once, as it does for a decrypted AdaptationSet.
func TestKeptAdaptationSetMissingKeyFollowsAddedKeys(t *testing.T) {
	dataDir := t.TempDir()
	storeCiphertextAudio(t, dataDir, 1)
	videoRep := audioLoc(dataDir)
	videoRep.RepID = "a1"
	if err := store.Write(videoRep.InitPath(), readFixture(t, "cenc", "video", "avc1", "init.mp4")); err != nil {
		t.Fatal(err)
	}
	r := loadedRegistry(t, dataDir)
	kids := func() []string {
		w, _ := warningOf(r.Warnings(nil, true), KindMissingKey)
		return w.KIDs
	}
	if got, want := kids(), []string{videoKID, audioKID}; !slices.Equal(got, want) {
		t.Fatalf("missing_key KIDs = %v, want %v", got, want)
	}
	r.AddKeys([]cenc.Key{mustKey(t, audioKey)}, nil)
	if got, want := kids(), []string{videoKID}; !slices.Equal(got, want) {
		t.Errorf("after the audio key: missing_key KIDs = %v, want %v", got, want)
	}
}

// reoffered adds keys to r and returns what AddKeys offered to fetch again.
func reoffered(r *Registry, keys ...cenc.Key) []string {
	var got []string
	r.AddKeys(keys, func(reps []string) { got = append(got, reps...) })
	return got
}

// AddKeys hands the representations the new keys unblock to reoffer, once
// the key epoch has advanced (so the next init preparation retries) and
// without holding the registry lock. Keys that unblock nothing do not call it.
func TestAddKeysReoffersWhatTheKeysUnblock(t *testing.T) {
	audio := readFixture(t, "cenc", "audio", "und", "mp4a.40.2", "init.mp4")
	r := decryptedVideo(t, t.TempDir(), videoKey)
	if _, err := r.prepareInit(context.Background(), task("r1"), audio, false, nil); err == nil {
		t.Fatal("r1 joined without its key")
	}

	var calls [][]string
	var epoch uint64
	reoffer := func(reps []string) {
		if r.KeyEpoch() == epoch {
			t.Error("reoffer ran before the key epoch advanced")
		}
		// The registry lock is free: taking it for writing must not block.
		r.mu.Lock()
		r.mu.Unlock()
		calls = append(calls, reps)
	}

	epoch = r.KeyEpoch()
	r.AddKeys([]cenc.Key{mustKey(t, missingKey)}, reoffer)
	if len(calls) != 0 {
		t.Fatalf("an unrelated key reoffered %v", calls)
	}
	epoch = r.KeyEpoch()
	r.AddKeys([]cenc.Key{mustKey(t, audioKey)}, reoffer)
	want := []string{queue.RepKey("c", "p0", "0", "r1")}
	if len(calls) != 1 || !slices.Equal(calls[0], want) {
		t.Errorf("reoffered %v, want [%v]", calls, want)
	}
}
