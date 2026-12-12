package dashdecrypt

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/index/indextest"
	"github.com/a840817a/sluice/internal/manifest"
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
	_, err := r.prepareInit(context.Background(), task, init, false, nil)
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
	r := newRegistry(t.TempDir(), "c", keySet(t, videoKey, audioKey))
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
	if ws := r.Warnings(all, presentation.TracksFromMPD(all).ServesHLS); len(ws) != 0 {
		t.Errorf("warnings = %+v, want none", ws)
	}
}

// A source may signal protection on the Representations instead of the
// AdaptationSet. Serve strips it there too, on copies.
func TestServeStripsRepresentationContentProtection(t *testing.T) {
	r := newRegistry(t.TempDir(), "c", keySet(t, videoKey, audioKey))
	p := fixtureMPD(t)
	video := p.Periods[0].AdaptationSets[0]
	for _, rep := range video.Representations {
		rep.ParsedContentProtections = video.ParsedContentProtections
	}
	video.ParsedContentProtections = nil
	if !video.Protected() {
		t.Fatal("Representation-level ContentProtection does not count as protected")
	}

	if err := prepare(r, p, "0", video.Representations[0].ID, "video", videoInit(t)); err != nil {
		t.Fatal(err)
	}
	if r.Serve(p).Periods[0].AdaptationSets[0].Protected() {
		t.Error("the decrypted video AdaptationSet still carries Representation-level ContentProtection")
	}
	if len(video.Representations[0].ParsedContentProtections) == 0 {
		t.Error("the source MPD was modified")
	}
}

// Serve leaves out a refused representation, so neither the manifest nor
// the HLS track list offers it, and an AdaptationSet whose every listed
// representation is refused, and leaves the source MPD alone.
func TestServeOmitsRepresentationsWhoseInitWasRefused(t *testing.T) {
	r := newRegistry(t.TempDir(), "c", keySet(t, videoKey, audioKey))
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

// Warnings adds hls_closed, after the registry's own warnings, for each
// AdaptationSet the served MPD still protects while the channel is not
// served as HLS.
func TestWarningsReportsHLSClosed(t *testing.T) {
	r := newRegistry(t.TempDir(), "c", keySet(t, videoKey))
	p := fixtureMPD(t)
	if err := prepare(r, p, "0", p.Periods[0].AdaptationSets[0].Representations[0].ID, "video", videoInit(t)); err != nil {
		t.Fatal(err)
	}
	if err := prepare(r, p, "1", p.Periods[0].AdaptationSets[1].Representations[0].ID, "audio", audioInit(t)); err != nil {
		t.Fatal(err)
	}
	served := r.Serve(p)
	servesHLS := presentation.TracksFromMPD(served).ServesHLS
	if servesHLS {
		t.Fatal("HLS served while the audio AdaptationSet is encrypted")
	}

	ws := r.Warnings(served, servesHLS)
	kinds := make([]string, len(ws))
	for i, w := range ws {
		kinds[i] = w.Kind
	}
	if !slices.Equal(kinds, []string{KindMissingKey, KindHLSClosed}) {
		t.Fatalf("warning kinds = %v, want missing_key then hls_closed", kinds)
	}
	closed := ws[1]
	if closed.Period != p.Periods[0].ID || closed.AdaptationSet != "1" || !slices.Equal(closed.KIDs, []string{audioKID}) {
		t.Errorf("hls_closed = %+v, want audio AdaptationSet 1 with KID %s", closed, audioKID)
	}

	if _, ok := warningOf(r.Warnings(served, true), KindHLSClosed); ok {
		t.Error("hls_closed reported for a channel served as HLS")
	}
	if _, ok := warningOf(r.Warnings(nil, false), KindHLSClosed); ok {
		t.Error("hls_closed reported without a served MPD")
	}
}

// The copies Serve makes of a decrypted AdaptationSet and its Representations
// keep what the origin said of the track besides its protection: Label and
// AudioChannelConfiguration, as they keep lang and Role.
func TestServeKeepsLabelsAndChannelConfigurations(t *testing.T) {
	r := newRegistry(t.TempDir(), "c", keySet(t, videoKey, audioKey))
	p := fixtureMPD(t)
	video := p.Periods[0].AdaptationSets[0]
	video.Labels = []imdp.Label{{ID: "1", Lang: "en", Text: "Main"}}
	video.ChannelConfigurations = []imdp.ChannelConfiguration{{SchemeIDURI: "urn:x", Value: "2"}}
	video.Representations[0].ChannelConfigurations = []imdp.ChannelConfiguration{{SchemeIDURI: "urn:x", Value: "6"}}
	// Serve copies a Representation only when it carries ContentProtection.
	rep := video.Representations[0]
	rep.ParsedContentProtections = append(rep.ParsedContentProtections, video.ParsedContentProtections...)

	if err := prepare(r, p, "0", video.Representations[0].ID, "video", videoInit(t)); err != nil {
		t.Fatal(err)
	}
	got := r.Serve(p).Periods[0].AdaptationSets[0]
	if got == video || got.Protected() {
		t.Fatal("the video AdaptationSet was not served as a clear copy")
	}
	if !slices.Equal(got.Labels, video.Labels) || !slices.Equal(got.ChannelConfigurations, video.ChannelConfigurations) {
		t.Errorf("the clear AdaptationSet has %+v %+v", got.Labels, got.ChannelConfigurations)
	}
	if !slices.Equal(got.Representations[0].ChannelConfigurations, video.Representations[0].ChannelConfigurations) {
		t.Errorf("the clear Representation has %+v", got.Representations[0].ChannelConfigurations)
	}
}

// The served manifest of a decrypt channel writes a Period's channel
// configurations by the same rule as any other: only when every audio
// Representation it lists has one, whether the AdaptationSets are served as
// the origin gave them or as the clear copies Serve makes.
func TestServeFollowsTheChannelConfigurationRule(t *testing.T) {
	for _, tc := range []struct {
		name        string
		unconfigure string // the audio AdaptationSet left without a configuration, "" for none
		decrypted   string // the audio AdaptationSet stored clear, "" for none
		want        int
	}{
		{name: "complete, none decrypted", want: 2},
		{name: "complete, first decrypted", decrypted: "1", want: 2},
		{name: "complete, second decrypted", decrypted: "2", want: 2},
		{name: "incomplete, none decrypted", unconfigure: "2"},
		{name: "incomplete, the configured one decrypted", unconfigure: "2", decrypted: "1"},
		{name: "incomplete, the unconfigured one decrypted", unconfigure: "2", decrypted: "2"},
		{name: "incomplete, first unconfigured and decrypted", unconfigure: "1", decrypted: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRegistry(t.TempDir(), "c", keySet(t, videoKey, audioKey))
			p := fixtureMPD(t)
			first := p.Periods[0].AdaptationSets[1]
			if len(first.Representations[0].ChannelConfigurations) == 0 {
				t.Fatal("the fixture's audio Representation has no configuration; this test proves nothing")
			}
			second := *first
			second.ID = "2"
			rep := *first.Representations[0]
			rep.ID = "a2"
			second.Representations = []*imdp.ParsedRepresentation{&rep}
			p.Periods[0].AdaptationSets = append(p.Periods[0].AdaptationSets, &second)
			if tc.unconfigure == "1" {
				first.Representations[0].ChannelConfigurations = nil
			} else if tc.unconfigure == "2" {
				rep.ChannelConfigurations = nil
			}
			if tc.decrypted != "" {
				as := p.Periods[0].AdaptationSets[1]
				if tc.decrypted == "2" {
					as = &second
				}
				if err := prepare(r, p, as.ID, as.Representations[0].ID, "audio", audioInit(t)); err != nil {
					t.Fatal(err)
				}
			}

			view := r.Serve(p)
			if (tc.decrypted != "") == (view == p) {
				t.Fatalf("Serve returned the source MPD: %v, with %q decrypted", view == p, tc.decrypted)
			}
			ci := index.NewChannelIndex(index.PublishAVBarrier, index.Retention{})
			var segs []indextest.Seg
			for _, as := range view.Periods[0].AdaptationSets {
				for _, rep := range as.Representations {
					ref := index.RepRef{PeriodID: view.Periods[0].ID, ASID: as.ID, RepID: rep.ID, MediaType: string(as.MediaType)}
					for no := uint64(1); no <= 3; no++ {
						segs = append(segs, indextest.Segs(ref, index.SegmentState{
							SegNo: no, StartPTS: int64(no-1) * 2000, EndPTS: int64(no) * 2000, Timescale: 1000,
						})...)
					}
				}
			}
			indextest.Publish(t, ci, segs...)
			out, err := manifest.Generate(view, ci.Snapshot(), manifest.GeneratorConfig{
				Mode: manifest.ModeStatic, GatewayBaseURL: "https://gw.example.com", ChannelID: "c",
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(string(out), "<AudioChannelConfiguration"); got != tc.want {
				t.Errorf("served %d AudioChannelConfiguration elements, want %d:\n%s", got, tc.want, out)
			}
		})
	}
}
