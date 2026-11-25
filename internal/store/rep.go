package store

// WriteSegment writes media segment segNo, stored with extension ext (ExtFMP4,
// ExtTS or ExtVTT), atomically to its SegmentPath. It returns that path, also
// when the write fails, so the caller can name it.
func (l RepLocation) WriteSegment(segNo uint64, ext string, data []byte) (string, error) {
	path := l.SegmentPath(segNo, ext)
	return path, Write(path, data)
}

// AppendRecord appends m to the representation's sidecar.
func (l RepLocation) AppendRecord(m SegmentMeta) error {
	return AppendSegmentMeta(l.SidecarPath(), m)
}

// Records reads the representation's sidecar, keyed by segment number. The
// last record written for a segment wins. A representation with no sidecar
// has no records.
func (l RepLocation) Records() (map[uint64]SegmentMeta, error) {
	records, err := ReadSegmentMeta(l.SidecarPath())
	if err != nil {
		return nil, err
	}
	return SegmentMetaByNo(records), nil
}

// CompactRecords rewrites the representation's sidecar keeping one record per
// segment still on disk, in whatever format the representation stores.
func (l RepLocation) CompactRecords() error {
	dir := l.Dir()
	return CompactSegmentMeta(l.SidecarPath(), func(segNo uint64) bool {
		return SegmentOnDisk(dir, segNo)
	})
}
