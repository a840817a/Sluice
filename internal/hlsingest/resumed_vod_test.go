package hlsingest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A gateway that restarts while the origin's playlist has already ended must
// still recognise that playlist as a finished asset on its first poll. The
// variant's state is seeded from the index, so "has this state seen a
// playlist" is not the same question as "is this the first poll".
func TestResumedStaticPlaylistReportsVOD(t *testing.T) {
	const playlist = "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXT-X-PLAYLIST-TYPE:VOD\n" +
		"#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:6.0,\ns0.ts\n#EXTINF:6.0,\ns1.ts\n" +
		"#EXTINF:6.0,\ns2.ts\n#EXT-X-ENDLIST\n"
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(playlist))
	}))
	defer origin.Close()

	w := restartedWatcher(t, heldSegments{"0": {"v0": {0}}})
	w.pollTargets = 1
	w.endedTargets = map[string]bool{}
	v := testVariant()
	v.url = origin.URL + "/v0.m3u8"

	w.pollVariant(context.Background(), v)

	if !w.OriginIsVOD() {
		t.Error("OriginIsVOD() = false after the first poll of an ended playlist, want true")
	}
	if got := w.vodVariantTotals["v0"]; got != 3 {
		t.Errorf("vodVariantTotals[v0] = %d, want 3", got)
	}
}
