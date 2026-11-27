package channel

import "context"

// Handle is what the rest of the gateway may do with a running channel:
// read what it serves and fetch the files behind that. It cannot change the
// channel or reach its ingest.
type Handle struct{ rt *channelRuntime }

// Serving returns the channel's state for one request. A caller takes it once
// and reads everything from that copy (see channelRuntime.Serving).
func (h *Handle) Serving() Serving { return h.rt.Serving() }

// Config returns a copy of the channel's current configuration.
func (h *Handle) Config() Config { return h.rt.Config() }

// ResolveKey fetches the AES-128 content key an HLS channel's playlist names.
func (h *Handle) ResolveKey(ctx context.Context, keyID string) ([]byte, error) {
	return h.rt.ResolveKey(ctx, keyID)
}

// SegmentPath returns the file of a published segment, or "" when the active
// index has none by that number.
func (h *Handle) SegmentPath(periodID, repID string, segNo uint64) string {
	return h.rt.ActiveIndex().PublishedSegmentPath(periodID, repID, segNo)
}

// InitPath returns the file of a representation's init segment, or "" when the
// active index has none.
func (h *Handle) InitPath(periodID, repID string) string {
	return h.rt.ActiveIndex().InitPath(periodID, repID)
}
