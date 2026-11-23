package pipeline

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/a840817a/sluice/internal/queue"
)

// countingKeys answers every key request with key, failing the first
// failures of them, and counts requests per URI.
type countingKeys struct {
	key []byte

	mu       sync.Mutex
	failures int
	calls    map[string]int
}

func (k *countingKeys) Get(_ context.Context, uri string) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.calls == nil {
		k.calls = make(map[string]int)
	}
	k.calls[uri]++
	if k.failures > 0 {
		k.failures--
		return nil, errors.New("key server down")
	}
	return k.key, nil
}

func (k *countingKeys) count(uri string) int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.calls[uri]
}

func encryptedTask(segNo uint64, keyURI string) *queue.SegmentTask {
	task := videoTask(segNo, queue.FormatTS)
	task.Encrypted, task.KeyURI, task.IV = true, keyURI, make([]byte, 16)
	return task
}

// Passthrough stores ciphertext as fetched and keyed, and captures each key
// into the key cache once, off the segment's path; a key whose capture
// failed is tried again by a later segment.
func TestHLSPassthroughWarmsEachKeyOnce(t *testing.T) {
	keys := &countingKeys{key: bytes.Repeat([]byte{7}, 16), failures: 1}
	pr := HLSPassthrough(keys)
	ctx := context.Background()
	cipherText := bytes.Repeat([]byte{0xAB}, 32)

	// The first request for k1 fails, so k1 is warmed again later.
	out, keyed, err := pr.Segment(ctx, encryptedTask(1, "https://keys/k1"), cipherText)
	if err != nil || !keyed || !bytes.Equal(out, cipherText) {
		t.Fatalf("Segment = %x, %v, %v; want the ciphertext, keyed", out, keyed, err)
	}
	pr.wait()
	for segNo := uint64(2); segNo <= 4; segNo++ {
		if _, _, err := pr.Segment(ctx, encryptedTask(segNo, "https://keys/k1"), cipherText); err != nil {
			t.Fatal(err)
		}
		if _, _, err := pr.Segment(ctx, encryptedTask(segNo, "https://keys/k2"), cipherText); err != nil {
			t.Fatal(err)
		}
	}
	pr.wait()
	if got := keys.count("https://keys/k1"); got != 2 {
		t.Errorf("k1 requested %d times, want 2 (once failing, once again)", got)
	}
	if got := keys.count("https://keys/k2"); got != 1 {
		t.Errorf("k2 requested %d times, want 1", got)
	}

	clear := tsSegment()
	out, keyed, err = pr.Segment(ctx, videoTask(9, queue.FormatTS), clear)
	if err != nil || keyed || !bytes.Equal(out, clear) {
		t.Errorf("unencrypted segment: Segment = %v, %v; want it as fetched, not keyed", keyed, err)
	}
}

// Decrypt mode stores the cleartext, which carries no key; a segment whose
// key cannot be had is an error.
func TestHLSDecryptProtectionDecrypts(t *testing.T) {
	key, iv := bytes.Repeat([]byte{7}, 16), bytes.Repeat([]byte{3}, 16)
	plain := tsSegment()
	task := encryptedTask(1, "https://keys/k1")
	task.IV = iv

	out, keyed, err := HLSDecrypt(fakeKeys{key: key}).Segment(context.Background(), task, encrypt(t, plain, key, iv))
	if err != nil || keyed || !bytes.Equal(out, plain) {
		t.Errorf("Segment = %d bytes, keyed %v, %v; want the cleartext, not keyed", len(out), keyed, err)
	}

	if _, _, err := HLSDecrypt(fakeKeys{err: errors.New("key server down")}).Segment(context.Background(), task, encrypt(t, plain, key, iv)); err == nil {
		t.Error("key server down: Segment returned no error")
	}

	out, keyed, err = HLSDecrypt(fakeKeys{key: key}).Segment(context.Background(), videoTask(2, queue.FormatTS), plain)
	if err != nil || keyed || !bytes.Equal(out, plain) {
		t.Errorf("unencrypted segment: Segment = %v, %v; want it as fetched, not keyed", keyed, err)
	}
}

// A channel without protection stores segments and inits as fetched.
func TestClearProtectionStoresAsFetched(t *testing.T) {
	pr := Clear()
	seg := fmp4Segment(90)
	out, keyed, err := pr.Segment(context.Background(), videoTask(1, queue.FormatFMP4), seg)
	if err != nil || keyed || !bytes.Equal(out, seg) {
		t.Errorf("Segment = %v, %v; want it as fetched, not keyed", keyed, err)
	}

	orig := fmp4Init(90000)
	var wrote []byte
	err = pr.StoreInit(context.Background(), videoTask(1, queue.FormatFMP4), orig,
		func() bool { return false }, nil, func(b []byte) error { wrote = b; return nil })
	if err != nil || !bytes.Equal(wrote, orig) {
		t.Errorf("StoreInit wrote %x, %v; want the init as fetched", wrote, err)
	}
	if pr.KeyEpoch() != 0 {
		t.Errorf("KeyEpoch = %d, want 0", pr.KeyEpoch())
	}
}
