package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/a840817a/sluice/internal/dashdecrypt"
	"github.com/a840817a/sluice/internal/hlskey"
	"github.com/a840817a/sluice/internal/queue"
)

// Protection is what a channel's key mode does to the segments and inits it
// ingests: whether they are decrypted before they are stored, and whether
// what is stored still needs a key. A channel has one, chosen when its
// pipeline is assembled, so no segment has to work its key mode out again.
type Protection interface {
	// Segment returns what to store of task's media segment, fetched as
	// data. keyed reports that it is still encrypted with task's HLS key,
	// so it can only be checked for length and its key line is recorded. A
	// segment it returns an error for is not stored.
	Segment(ctx context.Context, task *queue.SegmentTask, data []byte) (out []byte, keyed bool, err error)
	// StoreInit stores, with write, the init of task's representation that
	// the origin serves as orig. held reports whether the index holds a
	// segment of task's AdaptationSet, and fetch fetches the init of another
	// of its representations.
	StoreInit(ctx context.Context, task *queue.SegmentTask, orig []byte, held func() bool, fetch dashdecrypt.FetchInit, write func([]byte) error) error
	// KeyEpoch changes each time content keys are added; it is constant for
	// a channel that never adds any.
	KeyEpoch() uint64
	// Abandoned reports that task's segment, fetched as data, was dropped
	// unstored because its init could not be made usable, for err.
	Abandoned(task *queue.SegmentTask, data []byte, err error)
	// Stored reports that task's segment was stored and committed.
	// retainedSince is the index's ChannelIndex.RetainedSince, to be asked
	// only when needed.
	Stored(task *queue.SegmentTask, retainedSince func(periodID string) (float64, bool))
	// wait returns once nothing Segment started in the background is still
	// running, and what the protection recorded is durable.
	wait()
}

// Clear stores segments and inits as fetched.
func Clear() Protection { return clearProtection{} }

type clearProtection struct{}

// Segment reports a segment marked encrypted as keyed: it is stored as the
// ciphertext it was fetched as.
func (clearProtection) Segment(_ context.Context, task *queue.SegmentTask, data []byte) ([]byte, bool, error) {
	return data, task.Encrypted, nil
}

func (clearProtection) StoreInit(_ context.Context, _ *queue.SegmentTask, orig []byte, _ func() bool, _ dashdecrypt.FetchInit, write func([]byte) error) error {
	return write(orig)
}

func (clearProtection) KeyEpoch() uint64 { return 0 }

func (clearProtection) Abandoned(*queue.SegmentTask, []byte, error) {}

func (clearProtection) Stored(*queue.SegmentTask, func(string) (float64, bool)) {}

func (clearProtection) wait() {}

// HLSPassthrough stores AES-128 ciphertext as fetched, and captures the key of
// each encrypted segment into keys, off the segment's path so a slow key
// server never stalls ingest. The cache is disk-backed, so a key captured
// while the key server is reachable can still be served after it goes away.
func HLSPassthrough(keys KeyFetcher) Protection {
	return &hlsPassthrough{keys: keys, warmed: make(map[string]bool)}
}

type hlsPassthrough struct {
	clearProtection
	keys KeyFetcher
	// warmed tracks key server URIs already fetched into the key cache, so
	// each key is captured exactly once. Guarded by mu because the
	// reset-on-failure happens in a background goroutine.
	mu     sync.Mutex
	warmed map[string]bool
	// wg counts in-flight key-warming goroutines so wait can join them.
	// Without it a stopped channel keeps a key fetch — and its write into
	// the key cache — running for up to keyFetchTimeout.
	wg sync.WaitGroup
}

func (p *hlsPassthrough) Segment(ctx context.Context, task *queue.SegmentTask, data []byte) ([]byte, bool, error) {
	if !task.Encrypted {
		return data, false, nil
	}
	p.warm(ctx, task.KeyURI)
	return data, true, nil
}

// warm fetches the key at uri into the cache once, on a goroutine of its own
// rooted at ctx and bounded by keyFetchTimeout.
func (p *hlsPassthrough) warm(ctx context.Context, uri string) {
	if uri == "" || p.keys == nil {
		return
	}
	p.mu.Lock()
	if p.warmed[uri] {
		p.mu.Unlock()
		return
	}
	p.warmed[uri] = true
	p.mu.Unlock()

	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		ctx, cancel := context.WithTimeout(ctx, keyFetchTimeout)
		defer cancel()
		if _, err := p.keys.Get(ctx, uri); err != nil {
			slog.Warn("key warm failed", "err", err)
			// Allow a later segment to retry, since the key was not captured.
			p.mu.Lock()
			p.warmed[uri] = false
			p.mu.Unlock()
		}
	}()
}

func (p *hlsPassthrough) wait() { p.wg.Wait() }

// HLSDecrypt decrypts each AES-128 segment with its key from keys before it is
// stored, so what is stored is cleartext and carries no key.
func HLSDecrypt(keys KeyFetcher) Protection { return hlsDecrypt{keys: keys} }

type hlsDecrypt struct {
	clearProtection
	keys KeyFetcher
}

func (p hlsDecrypt) Segment(ctx context.Context, task *queue.SegmentTask, data []byte) ([]byte, bool, error) {
	if !task.Encrypted {
		return data, false, nil
	}
	plain, err := decryptAES128(ctx, p.keys, task, data)
	return plain, false, err
}

// decryptAES128 resolves the segment's content key and decrypts it.
func decryptAES128(ctx context.Context, keys KeyFetcher, task *queue.SegmentTask, data []byte) ([]byte, error) {
	if keys == nil {
		return nil, errors.New("no key fetcher configured for an encrypted channel")
	}
	if task.KeyURI == "" {
		return nil, errors.New("encrypted segment has no key URI")
	}
	// The fetch is bounded so a hung key server cannot stall a worker forever,
	// and rooted at the channel's context so stopping the channel does not have
	// to wait out that bound.
	ctx, cancel := context.WithTimeout(ctx, keyFetchTimeout)
	defer cancel()

	key, err := keys.Get(ctx, task.KeyURI)
	if err != nil {
		return nil, fmt.Errorf("fetch key: %w", err)
	}
	return hlskey.Decrypt(data, key, task.IV)
}

// DASHDecrypt decrypts, in place, the fMP4 media of the AdaptationSets r
// decrypts, and stores the init r decides on. A segment it cannot decrypt is
// dropped, since its AdaptationSet is stored clear; one whose samples rotate
// to a KID without a key is recorded as withheld and fetched again once the
// key is added (dashdecrypt.Registry.AddKeys, Run).
func DASHDecrypt(r *dashdecrypt.Registry) Protection { return dashDecrypt{r: r} }

type dashDecrypt struct {
	clearProtection
	r *dashdecrypt.Registry
	// refetch is set for the pipeline of a VOD's refetch.
	refetch bool
}

func (p dashDecrypt) Segment(_ context.Context, task *queue.SegmentTask, data []byte) ([]byte, bool, error) {
	if task.Format == queue.FormatFMP4 {
		if err := p.r.DecryptSegment(task, data); err != nil {
			return nil, false, err
		}
	}
	return data, task.Encrypted, nil
}

// StoreInit lets the registry store the init: a conversion of the
// AdaptationSet cannot swap its directory between the decision and the
// write, and one it completes starts only once the init is on disk.
func (p dashDecrypt) StoreInit(ctx context.Context, task *queue.SegmentTask, orig []byte, held func() bool, fetch dashdecrypt.FetchInit, write func([]byte) error) error {
	return p.r.StoreInit(ctx, task, orig, held(), fetch, write)
}

func (p dashDecrypt) KeyEpoch() uint64 { return p.r.KeyEpoch() }

// Abandoned lets the registry withhold a segment whose representation's
// init it refused for want of a key, so it is fetched again once the key
// is held (dashdecrypt.Registry.SegmentAbandoned).
func (p dashDecrypt) Abandoned(task *queue.SegmentTask, data []byte, err error) {
	p.r.SegmentAbandoned(task, data, err)
}

// Stored ends the withheld record of a segment a live ingest stored after
// all, and under a bounded record those the index let go of
// (dashdecrypt.Registry.SegmentStored). A refetch into a VOD leaves its
// segments recorded until the VOD is republished (DASHDecryptRefetch).
func (p dashDecrypt) Stored(task *queue.SegmentTask, retainedSince func(string) (float64, bool)) {
	if !p.refetch {
		p.r.SegmentStored(task, retainedSince)
	}
}

// wait writes the withheld records the processor changed
// (dashdecrypt.Registry.Flush), since the registry's flusher may have
// stopped before the processor's last segment: a stopped live ingest, a
// VOD transition's Join and a refetch each end with them on disk.
func (p dashDecrypt) wait() { p.r.Flush() }

// DASHDecryptRefetch is DASHDecrypt for the pipeline that fetches withheld
// segments into a VOD: storing one does not end its record, which the VOD
// ends once it has republished its manifests (dashdecrypt.Hooks.FetchBack).
func DASHDecryptRefetch(r *dashdecrypt.Registry) Protection {
	return dashDecrypt{r: r, refetch: true}
}
