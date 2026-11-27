package httpapi

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/hlskey"
)

var aesTestKey = []byte("0123456789abcdef")

// encryptSegment AES-128-CBC encrypts with PKCS#7 padding, as an HLS packager does.
func encryptSegment(t *testing.T, plaintext, iv []byte) []byte {
	t.Helper()
	block, err := aes.NewCipher(aesTestKey)
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	pad := aes.BlockSize - len(plaintext)%aes.BlockSize
	padded := append(append([]byte{}, plaintext...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(out, padded)
	return out
}

// seqIV is the IV an HLS client derives when EXT-X-KEY omits one.
func seqIV(seqNo uint64) []byte {
	iv := make([]byte, 16)
	binary.BigEndian.PutUint64(iv[8:], seqNo)
	return iv
}

// startEncryptedOrigin serves an AES-128 encrypted HLS stream. When ivInTag is
// false the playlist omits IV, forcing clients to derive it from the sequence
// number. keyHits counts requests to the key endpoint.
func startEncryptedOrigin(t *testing.T, segCount int, ivInTag bool, keyHits *int32) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()

	mux.HandleFunc("/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000\nmedia/v0.m3u8\n")
	})
	mux.HandleFunc("/key.bin", func(w http.ResponseWriter, r *http.Request) {
		if keyHits != nil {
			atomic.AddInt32(keyHits, 1)
		}
		w.Write(aesTestKey)
	})
	mux.HandleFunc("/media/v0.m3u8", func(w http.ResponseWriter, r *http.Request) {
		var b strings.Builder
		b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:0\n")
		keyLine := `#EXT-X-KEY:METHOD=AES-128,URI="../key.bin"`
		if ivInTag {
			keyLine += ",IV=0x000102030405060708090a0b0c0d0e0f"
		}
		b.WriteString(keyLine + "\n")
		for i := 0; i < segCount; i++ {
			fmt.Fprintf(&b, "#EXTINF:4.000,\nseg%d.ts\n", i)
		}
		fmt.Fprint(w, b.String())
	})
	mux.HandleFunc("/media/", func(w http.ResponseWriter, r *http.Request) {
		var n int
		if _, err := fmt.Sscanf(r.URL.Path, "/media/seg%d.ts", &n); err != nil {
			http.NotFound(w, r)
			return
		}
		iv := seqIV(uint64(n))
		if ivInTag {
			iv = []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}
		}
		w.Write(encryptSegment(t, tsSegment(n), iv))
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// encFixture starts a gateway with an enabled HLS channel "enc" on the
// origin at originURL, using keyMode.
func encFixture(t *testing.T, originURL, keyMode string) *fixture {
	t.Helper()
	f := newFixture(t)
	cfg := encChannelConfig(originURL)
	cfg.KeyMode = keyMode
	f.createChannel("enc", cfg)
	return f
}

func (f *fixture) fetchSegment(n int) []byte {
	f.t.Helper()
	code, body := f.get(fmt.Sprintf("/v1/channels/enc/segments/0/v0/%d.ts", n))
	if code != http.StatusOK {
		f.t.Fatalf("segment %d.ts: got %d", n, code)
	}
	return body
}

const encPlaylistPath = "/v1/channels/enc/media/v0.m3u8"

// TestAES128DecryptMode: the gateway decrypts during ingest and republishes in
// the clear, so stored segments are real TS and the playlist carries no key.
func TestAES128DecryptMode(t *testing.T) {
	origin := startEncryptedOrigin(t, 3, true, nil)
	f := encFixture(t, origin.URL, ch.KeyModeDecrypt)

	body := f.waitPlaylist(encPlaylistPath, 3)
	if strings.Contains(body, "EXT-X-KEY") {
		t.Errorf("decrypt-mode playlist must not advertise a key:\n%s", body)
	}

	got := f.fetchSegment(0)
	if !bytes.Equal(got, tsSegment(0)) {
		t.Error("decrypted segment does not match the original plaintext")
	}
	// Cleartext TS starts with the sync byte; ciphertext almost never would.
	if got[0] != 0x47 {
		t.Errorf("stored segment is not cleartext TS (first byte 0x%02x)", got[0])
	}
}

// TestAES128DecryptModePersistsKey: decrypt mode still writes the key it
// fetched to keys.json (ADR-0003), so a restart can resume ingest without the
// key server. The key proxy keeps refusing it (TestKeyProxyDisabledInDecryptMode).
func TestAES128DecryptModePersistsKey(t *testing.T) {
	origin := startEncryptedOrigin(t, 2, true, nil)
	f := encFixture(t, origin.URL, ch.KeyModeDecrypt)
	f.waitPlaylist(encPlaylistPath, 2)

	path := hlskey.KeyStorePath(f.DataDir, "enc")
	var data []byte
	waitFor(t, "keys.json to be written", func() bool {
		var err error
		data, err = os.ReadFile(path)
		return err == nil && len(data) > 0
	})
	if !bytes.Contains(data, []byte(hex.EncodeToString(aesTestKey))) &&
		!bytes.Contains(data, []byte(base64.StdEncoding.EncodeToString(aesTestKey))) {
		t.Errorf("keys.json at %s does not hold the fetched key: %q", path, data)
	}
}

// TestAES128PassthroughMode: segments stay encrypted on disk and the playlist
// points at the gateway's key proxy rather than the key server.
func TestAES128PassthroughMode(t *testing.T) {
	origin := startEncryptedOrigin(t, 3, true, nil)
	f := encFixture(t, origin.URL, ch.KeyModePassthrough)

	body := f.waitPlaylist(encPlaylistPath, 3)
	if !strings.Contains(body, "#EXT-X-KEY:METHOD=AES-128") {
		t.Fatalf("passthrough playlist must advertise a key:\n%s", body)
	}
	if strings.Contains(body, origin.URL) {
		t.Errorf("playlist leaks the key server URL:\n%s", body)
	}
	if !strings.Contains(body, "http://gw.test/v1/channels/enc/key/") {
		t.Errorf("key URI does not point at the gateway proxy:\n%s", body)
	}
	// The IV must be explicit, never left for the client to derive from our
	// renumbered media sequence.
	if !strings.Contains(body, "IV=0x") {
		t.Errorf("playlist omits an explicit IV:\n%s", body)
	}

	// Stored bytes are still ciphertext.
	got := f.fetchSegment(0)
	if bytes.Equal(got, tsSegment(0)) {
		t.Error("passthrough stored cleartext; segment should still be encrypted")
	}

	// The advertised key, fetched through the proxy, must actually decrypt it.
	keyID := hlskey.KeyID(origin.URL + "/key.bin")
	kw := f.do(httptest.NewRequest(http.MethodGet, "/v1/channels/enc/key/"+keyID, nil))
	if kw.Code != http.StatusOK {
		t.Fatalf("key proxy: got %d: %s", kw.Code, kw.Body.String())
	}
	if kw.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("key response Cache-Control = %q, want no-store", kw.Header().Get("Cache-Control"))
	}

	iv := []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}
	plain, err := hlskey.Decrypt(got, kw.Body.Bytes(), iv)
	if err != nil {
		t.Fatalf("decrypt with proxied key: %v", err)
	}
	if !bytes.Equal(plain, tsSegment(0)) {
		t.Error("proxied key did not correctly decrypt the served segment")
	}
}

// TestAES128DerivedIVWhenTagOmitsIt covers the case the JS reference project
// got wrong: no IV attribute, so it comes from the media sequence number.
func TestAES128DerivedIVWhenTagOmitsIt(t *testing.T) {
	origin := startEncryptedOrigin(t, 3, false, nil)
	f := encFixture(t, origin.URL, ch.KeyModeDecrypt)

	f.waitPlaylist(encPlaylistPath, 3)
	for n := 0; n < 3; n++ {
		if got := f.fetchSegment(n); !bytes.Equal(got, tsSegment(n)) {
			t.Errorf("segment %d decrypted incorrectly with a derived IV", n)
		}
	}
}

// TestKeyProxyRejectsUnknownKeyID is the SSRF guard: only key URIs seen in this
// channel's own playlists are resolvable.
func TestKeyProxyRejectsUnknownKeyID(t *testing.T) {
	origin := startEncryptedOrigin(t, 2, true, nil)
	f := encFixture(t, origin.URL, ch.KeyModePassthrough)
	f.waitPlaylist(encPlaylistPath, 2)

	evil := hlskey.KeyID("http://169.254.169.254/latest/meta-data/")
	if code, _ := f.get("/v1/channels/enc/key/" + evil); code != http.StatusNotFound {
		t.Errorf("unknown key ID: got %d, want 404", code)
	}
}

// TestKeyProxyDisabledInDecryptMode: content is already republished in the
// clear, so handing out the key would leak it for nothing.
func TestKeyProxyDisabledInDecryptMode(t *testing.T) {
	origin := startEncryptedOrigin(t, 2, true, nil)
	f := encFixture(t, origin.URL, ch.KeyModeDecrypt)
	f.waitPlaylist(encPlaylistPath, 2)

	keyID := hlskey.KeyID(origin.URL + "/key.bin")
	if code, _ := f.get("/v1/channels/enc/key/" + keyID); code != http.StatusNotFound {
		t.Errorf("key proxy in decrypt mode: got %d, want 404", code)
	}
}

// TestKeyFetchedOnceAcrossManySegments guards the key server against a
// stampede from the parallel segment workers.
func TestKeyFetchedOnceAcrossManySegments(t *testing.T) {
	var keyHits int32
	origin := startEncryptedOrigin(t, 8, true, &keyHits)
	f := encFixture(t, origin.URL, ch.KeyModeDecrypt)

	f.waitPlaylist(encPlaylistPath, 8)
	if n := atomic.LoadInt32(&keyHits); n != 1 {
		t.Errorf("key server hit %d times for 8 segments, want 1", n)
	}
}

// startEncryptedOriginWithData is like startEncryptedOrigin but takes a shared
// dataDir so a channel's segments/keys persist across a simulated restart.
func encChannelConfig(originURL string) ch.Config {
	return ch.Config{
		SourceType: ch.SourceHLS,
		KeyMode:    ch.KeyModePassthrough,
		SourceURL:  originURL + "/master.m3u8",
		Enabled:    true,
	}
}

// TestPassthroughKeySurvivesKeyServerDownRestart is the acceptance test for
// gateway-side key persistence: after the origin (and its key server) is gone,
// a restarted passthrough channel must still hand players a working key from
// disk, so the still-encrypted segments remain decryptable.
func TestPassthroughKeySurvivesKeyServerDownRestart(t *testing.T) {
	origin := startEncryptedOrigin(t, 3, true, nil)

	// --- first boot: ingest while the origin (and key server) is alive ---
	f := newFixture(t, withStoredChannel("enc", encChannelConfig(origin.URL)))
	f.waitPlaylist(encPlaylistPath, 3)
	// The key file must exist before we pull the plug.
	keyID := hlskey.KeyID(origin.URL + "/key.bin")
	keyPath := "/v1/channels/enc/key/" + keyID
	f.waitServed(keyPath)

	// --- the origin and its key server vanish entirely ---
	origin.Close()

	// --- restart: everything must come from disk ---
	f = f.reboot()

	// The playlist still advertises the key (from the sidecar), and the proxy
	// must now serve the key from the persisted store — no key server needed.
	kcode, key := f.get(keyPath)
	if kcode != http.StatusOK {
		t.Fatalf("key proxy after key-server-down restart: got %d, want 200", kcode)
	}
	if !bytesEqual(key, aesTestKey) {
		t.Errorf("restored key = %x, want %x", key, aesTestKey)
	}

	// End to end: fetch a still-encrypted segment and decrypt it with the
	// disk-served key, proving playback survives with the origin gone.
	scode, seg := f.get("/v1/channels/enc/segments/0/v0/0.ts")
	if scode != http.StatusOK {
		t.Fatalf("segment after restart: got %d", scode)
	}
	iv := []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}
	plain, err := hlskey.Decrypt(seg, key, iv)
	if err != nil {
		t.Fatalf("decrypt with disk-served key: %v", err)
	}
	if !bytesEqual(plain, tsSegment(0)) {
		t.Error("segment did not decrypt to the original after key-server-down restart")
	}
}

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
