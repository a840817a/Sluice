package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// An HLS source's audio renditions are served with the NAME and CHANNELS the
// source gave each: a NAME that is not the language stays, a rendition with a
// channel count keeps it, and one without gets none, however the others are.
func TestHLSSourceMasterKeepsEachRenditionsNameAndChannels(t *testing.T) {
	files := http.FileServer(http.Dir("../../testdata/tracks/hls"))
	mux := http.NewServeMux()
	mux.HandleFunc("/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:7\n"+
			`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="Main track",LANGUAGE="en",DEFAULT=YES,AUTOSELECT=YES,CHANNELS="2",URI="en.m3u8"`+"\n"+
			`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="Nihongo",LANGUAGE="ja",AUTOSELECT=YES,URI="ja.m3u8"`+"\n"+
			`#EXT-X-STREAM-INF:BANDWIDTH=60000,RESOLUTION=160x90,CODECS="avc1.42d00b,mp4a.40.2",AUDIO="aud"`+"\n"+
			"video.m3u8\n")
	})
	mux.Handle("/", files)
	origin := httptest.NewServer(mux)
	t.Cleanup(origin.Close)

	f := newFixture(t)
	f.createChannel("hn", hlsChannelConfig(origin.URL))
	f.waitVODReady("hn")
	f.waitPlaylist("/v1/channels/hn/media/v0.m3u8", 1)

	code, body := f.get("/v1/channels/hn/master.m3u8")
	if code != http.StatusOK {
		t.Fatalf("master: %d %s", code, body)
	}
	var got []string
	for _, line := range strings.Split(string(body), "\n") {
		if strings.HasPrefix(line, "#EXT-X-MEDIA:TYPE=AUDIO") {
			got = append(got, line[:strings.Index(line, ",URI=")])
		}
	}
	want := []string{
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="Main track",LANGUAGE="en",CHANNELS="2",DEFAULT=YES,AUTOSELECT=YES`,
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="Nihongo",LANGUAGE="ja"`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("audio renditions =\n%s\nwant\n%s\nmaster:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"), body)
	}
}
