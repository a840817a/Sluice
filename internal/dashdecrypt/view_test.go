package dashdecrypt

import (
	"context"
	"testing"

	imdp "github.com/a840817a/sluice/internal/mpd"
	"github.com/a840817a/sluice/internal/presentation"
	"github.com/a840817a/sluice/internal/queue"
)

// fixtureMPD parses the manifest of the cenc fixture: video AdaptationSet
// "0" and audio AdaptationSet "1", both protected.
func fixtureMPD(t *testing.T) *imdp.ParsedMPD {
	t.Helper()
	p, err := imdp.Parse(readFixture(t, "cenc", "manifest.mpd"))
	if err != nil {
		t.Fatal(err)
	}
	video, audio := p.Periods[0].AdaptationSets[0], p.Periods[0].AdaptationSets[1]
	if !video.Protected() || !audio.Protected() {
		t.Fatal("fixture AdaptationSets carry no ContentProtection; this test proves nothing")
	}
	return p
}

// prepare has r prepare init as representation repID of AdaptationSet asID
// of p's first period, as ingest would.
func prepare(r *Registry, p *imdp.ParsedMPD, asID, repID, mediaType string, init []byte) error {
	task := &queue.SegmentTask{ChannelID: "c", PeriodID: p.Periods[0].ID, ASID: asID, RepID: repID, MediaType: mediaType}
	_, err := r.PrepareInit(context.Background(), task, init, false, nil)
	return err
}

func videoInit(t *testing.T) []byte {
	return readFixture(t, "cenc", "video", "avc1", "init.mp4")
}

func audioInit(t *testing.T) []byte {
	return readFixture(t, "cenc", "audio", "und", "mp4a.40.2", "init.mp4")
}

// Serve strips the ContentProtection of exactly the AdaptationSets the
// registry decrypted, never touches the MPD it was given, and follows the
// registry as more are decrypted.
func TestServeStripsDecryptedContentProtection(t *testing.T) {
	r := NewRegistry(t.TempDir(), "c", keySet(t, videoKey, audioKey))
	p := fixtureMPD(t)
	video, audio := p.Periods[0].AdaptationSets[0], p.Periods[0].AdaptationSets[1]

	if got := r.Serve(p); got != p {
		t.Error("nothing decrypted, yet the MPD was copied")
	}

	if err := prepare(r, p, "0", video.Representations[0].ID, "video", videoInit(t)); err != nil {
		t.Fatal(err)
	}
	got := r.Serve(p)
	if got == p {
		t.Fatal("the served MPD did not follow a generation change")
	}
	if got.Periods[0].AdaptationSets[0].Protected() {
		t.Error("the decrypted video AdaptationSet still carries ContentProtection")
	}
	if got.Periods[0].AdaptationSets[1] != audio {
		t.Error("the encrypted audio AdaptationSet was changed")
	}
	if !video.Protected() || p.Periods[0].AdaptationSets[0] != video {
		t.Error("the source MPD was modified")
	}
	if r.Serve(p) != got {
		t.Error("an unchanged generation rebuilt the served MPD")
	}
	if presentation.TracksFromMPD(got).ServesHLS {
		t.Error("HLS served while the audio AdaptationSet is encrypted")
	}

	if err := prepare(r, p, "1", audio.Representations[0].ID, "audio", audioInit(t)); err != nil {
		t.Fatal(err)
	}
	all := r.Serve(p)
	if all.Periods[0].AdaptationSets[1].Protected() {
		t.Error("the decrypted audio AdaptationSet still carries ContentProtection")
	}
	if !presentation.TracksFromMPD(all).ServesHLS {
		t.Error("HLS not served once every AdaptationSet is clear")
	}
}

// Serve leaves out a refused representation, so neither the manifest nor
// the HLS track list offers it, and an AdaptationSet whose every listed
// representation is refused, and leaves the source MPD alone.
func TestServeLeavesOutRefusedRepresentations(t *testing.T) {
	r := NewRegistry(t.TempDir(), "c", keySet(t, videoKey, audioKey))
	p := fixtureMPD(t)
	video := p.Periods[0].AdaptationSets[0]
	original := video.Representations[0].ID
	joined := *video.Representations[0]
	joined.ID = "w"
	video.Representations = append(video.Representations, &joined)

	if err := prepare(r, p, "0", original, "video", videoInit(t)); err != nil {
		t.Fatal(err)
	}
	if err := prepare(r, p, "1", p.Periods[0].AdaptationSets[1].Representations[0].ID, "audio", audioInit(t)); err != nil {
		t.Fatal(err)
	}
	// The audio init, with a scheme the registry cannot decrypt, offered as
	// a representation joining the decrypted video AdaptationSet.
	if err := prepare(r, p, "0", "w", "video", withScheme(t, audioInit(t), "cens")); err == nil {
		t.Fatal("a representation the registry cannot decrypt joined the decrypted AdaptationSet")
	}

	got := r.Serve(p)
	reps := got.Periods[0].AdaptationSets[0].Representations
	if len(reps) != 1 || reps[0].ID != original {
		t.Errorf("video representations = %d, want %s only", len(reps), original)
	}
	if len(video.Representations) != 2 {
		t.Error("the source MPD lost a representation")
	}
	tracks := presentation.TracksFromMPD(got)
	if !tracks.ServesHLS || len(tracks.Variants) != 1 || tracks.Variants[0].RepID == "w" {
		t.Errorf("HLS variants = %+v, want the original video only", tracks.Variants)
	}

	// An MPD whose video AdaptationSet lists only the refused representation.
	only := fixtureMPD(t)
	only.Periods[0].AdaptationSets[0].Representations = []*imdp.ParsedRepresentation{&joined}
	if as := r.Serve(only).Periods[0].AdaptationSets; len(as) != 1 || as[0].ID != "1" {
		t.Errorf("AdaptationSets with every video representation refused = %d, want the audio one only", len(as))
	}
}
