package httpapi

import (
	"net/http"
	"strings"
	"testing"

	ch "github.com/a840817a/sluice/internal/channel"
)

// A SAMPLE-AES source must not be served as if it were clear. Either the
// gateway signals the protection (the playlist keeps an EXT-X-KEY) or it
// refuses the stream (a source error, failed segments, or no segments
// served). Serving its segments under a playlist with no key tag and a
// healthy status leaves the player with ciphertext it cannot know to decrypt.
func TestHLSSampleAESIsNotServedAsClear(t *testing.T) {
	for _, mode := range []string{ch.KeyModeDecrypt, ch.KeyModePassthrough} {
		t.Run(mode, func(t *testing.T) {
			key := `#EXT-X-KEY:METHOD=SAMPLE-AES,URI="key.bin",IV=0xD0751EDFB003EA35C389ADD87958526F`
			o := startTSOrigin(t, tsMasterMuxed, map[string][]string{"media.m3u8": segList("seg-", 2)}, "sample_aes", key)
			f := newTSFixture(t, o, mode)

			// The refusal is visible to the operator and names the method.
			st := f.status("c")
			if st.Progress == nil || st.Progress.SourceError == nil ||
				!strings.Contains(st.Progress.SourceError.Message, "SAMPLE-AES") {
				t.Errorf("status source error does not name SAMPLE-AES (progress=%+v)", st.Progress)
			}

			const playlist = "/v1/channels/c/media/v0.m3u8"
			code, body := f.get(playlist)
			pl := string(body)
			if code != http.StatusOK || !strings.Contains(pl, "#EXTINF") {
				return // refused: nothing is served as clear
			}
			flagged := st.Progress != nil && (st.Progress.SourceError != nil || st.Progress.SegmentsFailed > 0)
			if !strings.Contains(pl, "#EXT-X-KEY") && !flagged {
				t.Errorf("SAMPLE-AES source served as clear: playlist has segments but no EXT-X-KEY, and status shows no error (progress=%+v)\nplaylist:\n%s", st.Progress, pl)
			}
		})
	}
}
