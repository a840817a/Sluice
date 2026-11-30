// Package queue provides the priority task queue for segment download scheduling.
package queue

import (
	"strconv"
	"time"

	"github.com/a840817a/sluice/internal/store"
)

// SegmentFormat identifies the container the segment bytes are in. It is
// store's Format, which owns what each one means.
type SegmentFormat = store.Format

const (
	FormatFMP4   = store.FormatFMP4
	FormatTS     = store.FormatTS
	FormatWebVTT = store.FormatWebVTT
)

// HLSFields are the parts of a task that only an HLS source populates. DASH
// leaves every one of them at its zero value.
//
// They are embedded in SegmentTask rather than split into a separate task type
// because the broker and the fetch pool are deliberately shared by both
// protocols: one queue, one worker pool, one Result. Grouping them answers
// "does this field apply to my protocol?" in the type, while Go's field
// promotion leaves every read and assignment site (task.KeyURI, task.StartPTS,
// …) reading exactly as it did before.
//
// Note the zero values fail open, not closed: an unpopulated HLSFields
// describes a cleartext segment. That is correct for DASH, which is why it is
// the default — but it means a construction site that forgets to fill these in
// for an encrypted HLS source produces a playlist with no EXT-X-KEY over
// segments that are still ciphertext, which plays as silence rather than
// failing loudly.
type HLSFields struct {
	// StartPTS is the presentation start time in Timescale units, supplied by
	// the source at discovery time. Only used for FormatTS; fMP4 reads the
	// authoritative value out of the segment's tfdt box instead. Carrying it on
	// the task keeps the processor stateless about ordering, so out-of-order
	// fetch completion cannot corrupt a running accumulator.
	StartPTS int64

	// Discontinuity marks a timeline break immediately before this segment
	// (HLS EXT-X-DISCONTINUITY).
	Discontinuity bool

	// PersistMeta asks the processor to record this segment's metadata in the
	// per-representation sidecar. HLS sets it (both TS and fMP4) because its
	// timing, discontinuity, and key material cannot be fully recovered from the
	// files alone; DASH leaves it false since fMP4 tfdt already carries timing.
	PersistMeta bool

	// Encrypted marks a segment protected by HLS AES-128 (EXT-X-KEY). KeyURI is
	// the key server URL and IV the 16-byte initialization vector, either
	// taken from the tag or derived from the media sequence number.
	Encrypted bool
	KeyURI    string
	IV        []byte
}

// InitRef locates one representation's init segment at the origin: what a
// task's InitURL and init byte range say for that representation.
type InitRef struct {
	RepID          string
	InitURL        string
	InitRangeStart uint64
	InitRangeEnd   uint64
}

// DASHFields are the parts of a task that only a DASH source populates.
type DASHFields struct {
	// ASInits locates the init segment of every representation of the task's
	// AdaptationSet, this one's included. Decrypting an AdaptationSet during
	// ingest needs every representation's key ID before its first init is
	// stored. Tasks of one AdaptationSet share the slice; nobody modifies it.
	ASInits []InitRef
	// Start is where the MPD places the segment, in media time and Timescale
	// units, presentationTimeOffset included: what the segment's tfdt
	// should carry.
	Start uint64
}

// SegmentTask describes a single segment that needs to be fetched.
type SegmentTask struct {
	ChannelID string
	PeriodID  string
	ASID      string // AdaptationSet ID
	RepID     string
	MediaType string // "video" / "audio" / "text"
	SegNo     uint64
	URL       string // resolved absolute URL
	InitURL   string // init segment URL (same for all segs of this rep)

	// Format selects the container. MPEG-TS segments have no moof/tfdt, so
	// their timing cannot be recovered from the bytes and must be supplied by
	// the source (see StartPTS).
	Format SegmentFormat

	// HLSFields groups the parts only an HLS source populates.
	HLSFields
	// DASHFields groups the parts only a DASH source populates.
	DASHFields

	// Byte range for HTTP Range requests (SegmentBase / SegmentList byte-range).
	// Both zero means full-file download.
	RangeStart uint64
	RangeEnd   uint64

	// Byte range for the init segment (SegmentBase with <Initialization range="...">).
	// Both zero means full-file download of InitURL.
	InitRangeStart uint64
	InitRangeEnd   uint64

	// FallbackURLs holds alternative segment URLs for CDN retry.
	// Populated from <BaseURL>[1:] elements in the MPD. On each retry the
	// processor rotates: FallbackURLs[0] becomes URL and current URL is appended.
	FallbackURLs []string

	// Priority: lower value = higher urgency (closer to live edge gets 0).
	// For static VOD, all tasks start at the same priority and decay over retries.
	Priority int

	// Deadline after which this task is no longer worth fetching (live only).
	// Zero means no deadline (static VOD).
	Deadline time.Time

	// Segment duration and timescale (from SegmentTemplate/SegmentList), used to compute EndPTS.
	Duration  uint64 // in timescale units
	Timescale uint32

	// Retry state
	Retries   int
	NextRetry time.Time

	// preserve marks tasks admitted by a finite (completed) source. It is
	// broker-owned state: callers must use PushPreserving to set it.
	preserve bool
}

// Expired returns true if the task has passed its usefulness deadline.
func (t *SegmentTask) Expired() bool { return t.ExpiredAt(time.Now()) }

// ExpiredAt reports whether the task's deadline had passed at now.
func (t *SegmentTask) ExpiredAt(now time.Time) bool {
	return !t.Deadline.IsZero() && now.After(t.Deadline)
}

// Key returns a unique string identifying this task.
func (t *SegmentTask) Key() string {
	return RepKey(t.ChannelID, t.PeriodID, t.ASID, t.RepID) + "/" + strconv.FormatUint(t.SegNo, 10)
}

// RepKey identifies one representation within a channel. It is Key() without
// the segment number, and is what both ingest paths use to key their
// per-representation bookkeeping.
//
// It lives here, beside Key, because the two must agree: Key is defined as
// RepKey plus a segment number, and a divergence between them would break
// broker deduplication in a way no test asserts directly.
func RepKey(channelID, periodID, asID, repID string) string {
	return channelID + "/" + periodID + "/" + asID + "/" + repID
}

// RepKey returns the rep-level key for this task.
func (t *SegmentTask) RepKey() string {
	return RepKey(t.ChannelID, t.PeriodID, t.ASID, t.RepID)
}
