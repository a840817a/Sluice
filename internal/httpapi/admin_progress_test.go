package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	ch "github.com/a840817a/sluice/internal/channel"
)

// These tests drive the VOD origin from hls_e2e_test.go: a playlist terminated by
// EXT-X-ENDLIST on its first response, which is what makes its length trustworthy
// as a segment total.

// hlsVODChannel is the config of a channel on the VOD HLS origin at originURL.
func hlsVODChannel(originURL string) ch.Config {
	return ch.Config{
		SourceType: ch.SourceHLS,
		SourceURL:  originURL + "/master.m3u8",
		Enabled:    true,
	}
}

// TestAdminProgressReportsVODDownload is the end-to-end proof of the download
// progress display: a bounded source must report a real total and a stored count
// that converges on it.
//
// The bug this replaces made the old UI show 100% permanently, because the total
// it divided by was derived from the same ring buffer as the completed count.
func TestAdminProgressReportsVODDownload(t *testing.T) {
	const segCount = 6
	origin := startHLSVODOrigin(t, segCount)
	f := newFixture(t)
	f.createChannel("vod1", hlsVODChannel(origin.URL))

	// Wait for ingest to finish, reading only through the admin API.
	final := f.waitStatus("vod1", fmt.Sprintf("%d stored segments and a known total", segCount), func(st ch.ChannelStatus) bool {
		p := st.Progress
		return p != nil && p.SegmentsStored >= segCount && p.TotalKnown
	}).Progress

	if final.TotalSegments != segCount {
		t.Errorf("TotalSegments = %d, want %d", final.TotalSegments, segCount)
	}
	if !final.TotalKnown {
		t.Error("TotalKnown = false for a VOD source, want true")
	}
	if final.TotalCapped {
		t.Error("TotalCapped = true for a 6-segment playlist, want false")
	}
	if final.SegmentsStored != segCount {
		t.Errorf("SegmentsStored = %d, want %d", final.SegmentsStored, segCount)
	}
	// The count must never exceed the total. A duplicate commit counted twice is
	// exactly how a download bar ends up reporting 110%.
	if final.SegmentsStored > final.TotalSegments {
		t.Errorf("SegmentsStored %d exceeds TotalSegments %d",
			final.SegmentsStored, final.TotalSegments)
	}
	if final.BytesStored == 0 {
		t.Error("BytesStored = 0 after storing segments")
	}
	if final.SegmentsDropped != 0 {
		t.Errorf("SegmentsDropped = %d on a healthy ingest, want 0", final.SegmentsDropped)
	}
	if final.SourceError != nil {
		t.Errorf("SourceError = %+v on a healthy ingest, want nil", final.SourceError)
	}
	if final.StartedAt.IsZero() {
		t.Error("StartedAt is zero")
	}
	if final.LastSegmentAt == nil {
		t.Error("LastSegmentAt is nil after storing segments")
	}
}

// TestAdminProgressSurvivesRepeatedPolling pins that reading the status twice in
// a row does not change it. The UI polls every two seconds, so any accidental
// mutation in the read path would corrupt the numbers it displays.
func TestAdminProgressSurvivesRepeatedPolling(t *testing.T) {
	const segCount = 4
	origin := startHLSVODOrigin(t, segCount)
	f := newFixture(t)
	f.createChannel("vod2", hlsVODChannel(origin.URL))

	f.waitStatus("vod2", fmt.Sprintf("%d stored segments", segCount), func(st ch.ChannelStatus) bool {
		return st.Progress != nil && st.Progress.SegmentsStored >= segCount
	})

	first := f.status("vod2").Progress
	second := f.status("vod2").Progress
	if first == nil || second == nil {
		t.Fatal("progress absent")
	}
	if first.SegmentsStored != second.SegmentsStored {
		t.Errorf("SegmentsStored changed between reads: %d then %d",
			first.SegmentsStored, second.SegmentsStored)
	}
	if first.TotalSegments != second.TotalSegments {
		t.Errorf("TotalSegments changed between reads: %d then %d",
			first.TotalSegments, second.TotalSegments)
	}
}

// TestAdminStatusIncludesTracks checks the per-track breakdown reaches the API
// with its descriptive fields populated from the HLS multivariant playlist.
func TestAdminStatusIncludesTracks(t *testing.T) {
	origin := startHLSVODOrigin(t, 3)
	f := newFixture(t)
	f.createChannel("vod3", hlsVODChannel(origin.URL))

	tracks := f.waitStatus("vod3", "tracks to appear in the status response", func(st ch.ChannelStatus) bool {
		return len(st.Tracks) > 0
	}).Tracks

	v0 := tracks[0]
	if v0.RepID != "v0" {
		t.Errorf("tracks[0].RepID = %q, want v0", v0.RepID)
	}
	// Decoration from EXT-X-STREAM-INF: BANDWIDTH=800000, RESOLUTION=640x360.
	if v0.Bandwidth != 800000 {
		t.Errorf("Bandwidth = %d, want 800000", v0.Bandwidth)
	}
	if v0.Width != 640 || v0.Height != 360 {
		t.Errorf("resolution = %dx%d, want 640x360", v0.Width, v0.Height)
	}
	if v0.Codecs == "" {
		t.Error("Codecs is empty, want the value from the multivariant playlist")
	}
	if v0.Published+v0.Committed == 0 {
		t.Errorf("track has no segments: %+v", v0)
	}
}

// TestAdminStatusOmitsProgressForStoppedChannel pins that a configured but
// not-running channel reports no progress object at all, rather than a zeroed one
// that would render as a stalled channel.
func TestAdminStatusOmitsProgressForStoppedChannel(t *testing.T) {
	// The config goes into the store rather than through the create endpoint,
	// which always starts what it creates (it forces Enabled = true). A
	// channel present in the store but not running is exactly the state this
	// test is about.
	f := newFixture(t, withStoredChannel("stopped1", ch.Config{
		SourceURL: "http://origin.invalid/live.mpd",
		Enabled:   false,
	}))

	list := f.admin(http.MethodGet, "/admin/api/channels", nil)
	var out map[string]struct {
		Status map[string]json.RawMessage `json:"status"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	entry, ok := out["stopped1"]
	if !ok {
		t.Fatalf("channel absent: %s", list.Body.String())
	}
	if _, present := entry.Status["progress"]; present {
		t.Errorf("progress key present for a stopped channel: %s", list.Body.String())
	}
	if _, present := entry.Status["tracks"]; present {
		t.Errorf("tracks key present for a stopped channel: %s", list.Body.String())
	}
}
