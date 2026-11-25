package store

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"

	"github.com/a840817a/sluice/internal/validate"
)

// StoredSegment is one media segment a representation holds on disk, with
// the timing and key material a restart reads back for it. InitPath is empty
// for a self-contained segment (MPEG-TS, WebVTT).
type StoredSegment struct {
	Path, InitPath string
	SegmentMeta
}

// Segments reads back the media segments in the representation's directory,
// in segment number order. A representation with no directory has none.
//
// An fMP4 segment is timed from its tfdt box and its init's timescale; its
// discontinuity flag and key material come from its record, if it has one.
// While the init is not ready (validate.ReadInitTimescale fails) the
// representation's fMP4 segments are all left out, as they are during
// ingest, and a segment whose tfdt cannot be read is left out. An MPEG-TS or
// WebVTT segment has no timing of its own: it is read back from its record,
// and left out when it has none, since it cannot be placed on the timeline.
func (l RepLocation) Segments() ([]StoredSegment, error) {
	dir := l.Dir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	records, err := l.Records()
	if err != nil {
		slog.Warn("segment metadata read failed", "rep", l.RepID, "err", err)
	}

	initPath := l.InitPath()
	timescale, initErr := validate.ReadInitTimescale(initPath)
	initWarned := false

	var out, fmp4 []StoredSegment
	for _, e := range entries {
		segNo, ext, ok := ParseSegmentFile(e.Name())
		if !ok {
			continue
		}
		path := filepath.Join(dir, e.Name())
		m, recorded := records[segNo]
		if ext == ExtTS || ext == ExtVTT {
			if recorded {
				out = append(out, StoredSegment{Path: path, SegmentMeta: m})
			}
			continue
		}
		if initErr != nil {
			if !initWarned {
				slog.Warn("skipping fMP4 representation: init is not ready", "path", initPath, "err", initErr)
				initWarned = true
			}
			continue
		}
		pts, err := validate.ReadStartPTS(path)
		if err != nil {
			continue
		}
		fmp4 = append(fmp4, StoredSegment{Path: path, InitPath: initPath, SegmentMeta: SegmentMeta{
			SegNo:         segNo,
			StartPTS:      int64(pts),
			Timescale:     timescale,
			Discontinuity: m.Discontinuity,
			KeyURI:        m.KeyURI,
			IV:            m.IV,
		}})
	}

	// An fMP4 segment ends where the next one starts. Directory listings are
	// lexical ("10.m4s" before "2.m4s"), so sort first.
	sort.Slice(fmp4, func(i, j int) bool { return fmp4[i].SegNo < fmp4[j].SegNo })
	// lastGoodDur is the most recent duration measured between two segments
	// that are actually adjacent. A delta taken across a hole measures the
	// hole, not the segment: a channel that shed segments, or an ingest that
	// fetched stragglers far past its contiguous run, otherwise leaves the
	// segment before the hole claiming every second of it — and that duration
	// goes straight into the VOD's SegmentTimeline and presentation duration.
	var lastGoodDur int64
	for i := range fmp4 {
		s := &fmp4[i]
		s.EndPTS = s.StartPTS
		switch {
		case i+1 < len(fmp4) && fmp4[i+1].SegNo == s.SegNo+1:
			// End time = start of the next segment, which is only this
			// segment's end when the two really do adjoin.
			s.EndPTS = fmp4[i+1].StartPTS
			lastGoodDur = fmp4[i+1].StartPTS - s.StartPTS
		case lastGoodDur > 0:
			// Last segment, or one whose successor is missing: estimate from
			// the last adjacent pair seen.
			s.EndPTS = s.StartPTS + lastGoodDur
		}
	}

	out = append(out, fmp4...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].SegNo < out[j].SegNo })
	return out, nil
}

// WriteSegment writes media segment segNo, stored with extension ext (ExtFMP4,
// ExtTS or ExtVTT), atomically to its SegmentPath. It returns that path, also
// when the write fails, so the caller can name it.
func (l RepLocation) WriteSegment(segNo uint64, ext string, data []byte) (string, error) {
	path := l.SegmentPath(segNo, ext)
	return path, Write(path, data)
}

// AppendRecord appends m to the representation's sidecar.
func (l RepLocation) AppendRecord(m SegmentMeta) error {
	return appendSegmentMeta(l.SidecarPath(), m)
}

// Records reads the representation's sidecar, keyed by segment number. The
// last record written for a segment wins. A representation with no sidecar
// has no records.
func (l RepLocation) Records() (map[uint64]SegmentMeta, error) {
	records, err := readSegmentMeta(l.SidecarPath())
	if err != nil {
		return nil, err
	}
	return segmentMetaByNo(records), nil
}

// CompactRecords rewrites the representation's sidecar keeping one record per
// segment still on disk, in whatever format the representation stores.
func (l RepLocation) CompactRecords() error {
	dir := l.Dir()
	return compactSegmentMeta(l.SidecarPath(), func(segNo uint64) bool {
		return SegmentOnDisk(dir, segNo)
	})
}

// StoredFile is one media segment file in a representation's directory.
type StoredFile struct {
	SegNo uint64
	Path  string
	Ext   string
	Size  int64
}

// RepFiles lists the media segment files in the representation directory
// dir, keyed by segment number, with one directory read. A directory that
// does not exist holds none. When a segment number has files in more than
// one format, fMP4 wins over MPEG-TS over WebVTT, as SegmentOnDisk looks
// them up.
func RepFiles(dir string) (map[uint64]StoredFile, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	out := make(map[uint64]StoredFile)
	for _, e := range entries {
		segNo, ext, ok := ParseSegmentFile(e.Name())
		if !ok || e.IsDir() {
			continue
		}
		if prev, dup := out[segNo]; dup && slices.Index(segmentExts, prev.Ext) < slices.Index(segmentExts, ext) {
			continue
		}
		var size int64
		if info, err := e.Info(); err == nil {
			size = info.Size()
		}
		out[segNo] = StoredFile{SegNo: segNo, Path: filepath.Join(dir, e.Name()), Ext: ext, Size: size}
	}
	return out, nil
}

// RepairRecords rewrites the representation's sidecar so it holds a record for
// every segment file on disk that known or the old sidecar has one for. A
// record in known wins over the sidecar's; a record for a segment no longer on
// disk is dropped. It returns the numbers, sorted, of the MPEG-TS and WebVTT
// segments that still have no record: they carry no timing of their own, so a
// rebuild leaves them out. An fMP4 segment without a record is not reported,
// because the rebuild times it from its tfdt box.
//
// A representation with no segment files is left alone.
func (l RepLocation) RepairRecords(known []SegmentMeta) (unplaced []uint64, err error) {
	files, err := RepFiles(l.Dir())
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, nil
	}
	records, err := l.Records()
	if err != nil {
		return nil, err
	}
	for _, m := range known {
		records[m.SegNo] = m
	}
	numbers := make([]uint64, 0, len(files))
	for n := range files {
		numbers = append(numbers, n)
	}
	slices.Sort(numbers)
	var data []byte
	for _, n := range numbers {
		m, ok := records[n]
		if !ok {
			if ext := files[n].Ext; ext == ExtTS || ext == ExtVTT {
				unplaced = append(unplaced, n)
			}
			continue
		}
		line, err := json.Marshal(m)
		if err != nil {
			return unplaced, err
		}
		data = append(append(data, line...), '\n')
	}
	return unplaced, WriteDurable(l.SidecarPath(), data, 0o644)
}
