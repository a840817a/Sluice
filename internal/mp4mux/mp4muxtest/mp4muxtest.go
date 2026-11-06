// Package mp4muxtest reads MP4 files with go-mp4, independently of the
// code in internal/mp4mux that writes them, so a test can compare what the
// muxer wrote with what it was given.
package mp4muxtest

import (
	"bytes"
	"fmt"

	mp4 "github.com/abema/go-mp4"
)

// Sample is one sample as a reader sees it.
type Sample struct {
	Data   []byte
	DTS    int64
	CTSOff int64
	Dur    int64
	Sync   bool
	Off    int64 // file offset (progressive files)
}

// Edit is one edit list entry.
type Edit struct {
	Dur       uint64 // movie timescale ticks
	MediaTime int64  // -1 for an empty edit
}

// Track is one track of a file.
type Track struct {
	ID             uint32
	Handler        string
	Timescale      uint32
	Language       string
	MdhdVersion    uint8
	TkhdVersion    uint8
	ElstVersion    uint8
	MdhdDuration   uint64
	TkhdDuration   uint64
	AltGroup       int16
	Width, Height  uint32
	Edits          []Edit
	Samples        []Sample
	Chunks         int
	StsdEntries    int
	HasSTSS        bool
	CTTSVersion    int
	HasCTTS        bool
	SampleDescIdx  []uint32 // per sample, from stsc
	MaxChunkTicks  int64    // longest chunk, in track ticks
	ChunkFirst     []int    // index of each chunk's first sample
	movieTimescale uint32
}

// File is a progressive MP4.
type File struct {
	Major          string
	Brands         []string
	MovieTimescale uint32
	MovieDuration  uint64
	MvhdVersion    uint8
	Tracks         []*Track
	MoovOffset     int64
	MdatOffset     int64
	MdatHeader     int64
	MdatEnd        int64
	Size           int64
	Boxes          []string // top-level box types in order
}

// PTS returns the presentation time in seconds of sample i, edits applied
// the way a simple player does: an empty edit delays, the media edit's
// media_time is where the track starts.
func (t *Track) PTS(i int) float64 {
	var delay float64
	var media int64
	for _, e := range t.Edits {
		if e.MediaTime == -1 {
			delay += float64(e.Dur) / float64(t.movieTimescale)
		} else {
			media = e.MediaTime
			break
		}
	}
	s := t.Samples[i]
	return delay + float64(s.DTS+s.CTSOff-media)/float64(t.Timescale)
}

// End returns the end of the last sample in seconds, before edits.
func (t *Track) End() float64 {
	if len(t.Samples) == 0 {
		return 0
	}
	l := t.Samples[len(t.Samples)-1]
	return float64(l.DTS+l.Dur) / float64(t.Timescale)
}

// Read parses a progressive file and checks its structure: moov before
// mdat, and every sample inside the mdat payload.
func Read(data []byte) (*File, error) {
	f := &File{Size: int64(len(data)), MoovOffset: -1, MdatOffset: -1}
	var cur *Track
	var (
		stsz *mp4.Stsz
		stts *mp4.Stts
		ctts *mp4.Ctts
		stsc *mp4.Stsc
		offs []uint64
		stss *mp4.Stss
	)
	// Sample tables are resolved after the whole file is read, because the
	// mdat comes after the moov.
	var pending []func() error
	flush := func() {
		if cur == nil {
			return
		}
		tr, sz, ts, ct, sc, of, ss := cur, stsz, stts, ctts, stsc, offs, stss
		stsz, stts, ctts, stsc, offs, stss = nil, nil, nil, nil, nil, nil
		pending = append(pending, func() error {
			if sz == nil || ts == nil || sc == nil || of == nil {
				return fmt.Errorf("track %d: incomplete sample table", tr.ID)
			}
			return fill(f, tr, data, sz, ts, ct, sc, of, ss)
		})
	}
	_, err := mp4.ReadBoxStructure(bytes.NewReader(data), func(h *mp4.ReadHandle) (any, error) {
		t := h.BoxInfo.Type
		if len(h.Path) == 1 {
			f.Boxes = append(f.Boxes, t.String())
			switch t {
			case mp4.BoxTypeMoov():
				f.MoovOffset = int64(h.BoxInfo.Offset)
			case mp4.BoxTypeMdat():
				if f.MdatOffset < 0 {
					f.MdatOffset = int64(h.BoxInfo.Offset)
					f.MdatHeader = int64(h.BoxInfo.HeaderSize)
					f.MdatEnd = int64(h.BoxInfo.Offset + h.BoxInfo.Size)
				}
				return nil, nil
			}
		}
		if t == mp4.BoxTypeMdat() {
			return nil, nil
		}
		box, _, err := h.ReadPayload()
		if err != nil {
			return nil, err
		}
		switch b := box.(type) {
		case *mp4.Ftyp:
			f.Major = string(b.MajorBrand[:])
			for _, c := range b.CompatibleBrands {
				f.Brands = append(f.Brands, string(c.CompatibleBrand[:]))
			}
		case *mp4.Mvhd:
			f.MovieTimescale = b.Timescale
			f.MovieDuration = b.GetDuration()
			f.MvhdVersion = b.GetVersion()
		case *mp4.Tkhd:
			flush()
			cur = &Track{ID: b.TrackID, TkhdDuration: b.GetDuration(), TkhdVersion: b.GetVersion(), AltGroup: b.AlternateGroup,
				Width: uint32(b.GetWidthInt()), Height: uint32(b.GetHeightInt()), movieTimescale: f.MovieTimescale}
			f.Tracks = append(f.Tracks, cur)
		case *mp4.Mdhd:
			cur.Timescale = b.Timescale
			cur.MdhdDuration = b.GetDuration()
			cur.MdhdVersion = b.GetVersion()
			cur.Language = string(b.Language[:])
		case *mp4.Hdlr:
			cur.Handler = string(b.HandlerType[:])
		case *mp4.Elst:
			cur.ElstVersion = b.GetVersion()
			for i := range b.Entries {
				cur.Edits = append(cur.Edits, Edit{Dur: b.GetSegmentDuration(i), MediaTime: b.GetMediaTime(i)})
			}
		case *mp4.Stsd:
			cur.StsdEntries = int(b.EntryCount)
		case *mp4.Stsz:
			stsz = b
		case *mp4.Stts:
			stts = b
		case *mp4.Ctts:
			ctts = b
			cur.CTTSVersion = int(b.GetVersion())
			cur.HasCTTS = true
		case *mp4.Stsc:
			stsc = b
		case *mp4.Stss:
			stss = b
			cur.HasSTSS = true
		case *mp4.Co64:
			offs = b.ChunkOffset
			if offs == nil {
				offs = []uint64{}
			}
		case *mp4.Stco:
			offs = make([]uint64, len(b.ChunkOffset))
			for i, v := range b.ChunkOffset {
				offs[i] = uint64(v)
			}
		}
		switch t {
		case mp4.BoxTypeMoov(), mp4.BoxTypeTrak(), mp4.BoxTypeMdia(), mp4.BoxTypeMinf(), mp4.BoxTypeStbl(), mp4.BoxTypeEdts():
			return h.Expand()
		}
		return nil, nil
	})
	if err != nil {
		return nil, err
	}
	flush()
	if f.MoovOffset < 0 || f.MdatOffset < 0 {
		return nil, fmt.Errorf("missing moov or mdat")
	}
	if f.MoovOffset > f.MdatOffset {
		return nil, fmt.Errorf("mdat at %d precedes moov at %d", f.MdatOffset, f.MoovOffset)
	}
	for _, p := range pending {
		if err := p(); err != nil {
			return nil, err
		}
	}
	return f, nil
}

func fill(f *File, tr *Track, data []byte, stsz *mp4.Stsz, stts *mp4.Stts, ctts *mp4.Ctts, stsc *mp4.Stsc, offs []uint64, stss *mp4.Stss) error {
	n := int(stsz.SampleCount)
	sizes := make([]uint32, n)
	for i := range sizes {
		if stsz.SampleSize != 0 {
			sizes[i] = stsz.SampleSize
		} else {
			sizes[i] = stsz.EntrySize[i]
		}
	}
	tr.Samples = make([]Sample, n)
	i := 0
	var dts int64
	for _, e := range stts.Entries {
		for range e.SampleCount {
			if i >= n {
				return fmt.Errorf("stts has more samples than stsz")
			}
			tr.Samples[i].DTS = dts
			tr.Samples[i].Dur = int64(e.SampleDelta)
			dts += int64(e.SampleDelta)
			i++
		}
	}
	if i != n {
		return fmt.Errorf("stts covers %d samples, stsz %d", i, n)
	}
	if ctts != nil {
		i = 0
		for _, e := range ctts.Entries {
			for k := range e.SampleCount {
				_ = k
				if i >= n {
					return fmt.Errorf("ctts has more samples than stsz")
				}
				if ctts.GetVersion() == 0 {
					tr.Samples[i].CTSOff = int64(e.SampleOffsetV0)
				} else {
					tr.Samples[i].CTSOff = int64(e.SampleOffsetV1)
				}
				i++
			}
		}
		if i != n {
			return fmt.Errorf("ctts covers %d samples, stsz %d", i, n)
		}
	}
	for i := range tr.Samples {
		tr.Samples[i].Sync = stss == nil || tr.Handler != "vide"
	}
	if stss != nil && tr.Handler == "vide" {
		for _, s := range stss.SampleNumber {
			tr.Samples[s-1].Sync = true
		}
	}
	tr.Chunks = len(offs)
	tr.SampleDescIdx = make([]uint32, n)
	si := 0
	for c := range offs {
		// The stsc entry in force for chunk c+1.
		var per, desc uint32
		for _, e := range stsc.Entries {
			if e.FirstChunk <= uint32(c)+1 {
				per, desc = e.SamplesPerChunk, e.SampleDescriptionIndex
			}
		}
		off := int64(offs[c])
		tr.ChunkFirst = append(tr.ChunkFirst, si)
		var ticks int64
		for k := uint32(0); k < per; k++ {
			if si >= n {
				return fmt.Errorf("chunks cover more samples than stsz")
			}
			s := &tr.Samples[si]
			start := f.MdatOffset + f.MdatHeader
			if off < start || off+int64(sizes[si]) > f.MdatEnd || off+int64(sizes[si]) > int64(len(data)) {
				return fmt.Errorf("track %d sample %d at %d (%d bytes) is outside the mdat payload [%d,%d)", tr.ID, si, off, sizes[si], start, f.MdatEnd)
			}
			s.Off = off
			s.Data = data[off : off+int64(sizes[si])]
			tr.SampleDescIdx[si] = desc
			off += int64(sizes[si])
			ticks += s.Dur
			si++
		}
		tr.MaxChunkTicks = max(tr.MaxChunkTicks, ticks)
	}
	if si != n {
		return fmt.Errorf("track %d: chunks cover %d samples, stsz %d", tr.ID, si, n)
	}
	return nil
}

// ReadFragmented reads the samples of one track from an init segment and
// media segments the straightforward way: tfhd/trun with every default
// applied, data offsets relative to the moof.
func ReadFragmented(init []byte, segs ...[]byte) (*Track, error) {
	trex := map[uint32]*mp4.Trex{}
	tr := &Track{}
	var dts int64
	_, err := mp4.ReadBoxStructure(bytes.NewReader(init), func(h *mp4.ReadHandle) (any, error) {
		box, _, err := h.ReadPayload()
		if err != nil {
			return nil, err
		}
		switch b := box.(type) {
		case *mp4.Trex:
			trex[b.TrackID] = b
		case *mp4.Tkhd:
			tr.ID = b.TrackID
		case *mp4.Mdhd:
			tr.Timescale = b.Timescale
		case *mp4.Hdlr:
			tr.Handler = string(b.HandlerType[:])
		}
		switch h.BoxInfo.Type {
		case mp4.BoxTypeMoov(), mp4.BoxTypeTrak(), mp4.BoxTypeMdia(), mp4.BoxTypeMvex():
			return h.Expand()
		}
		return nil, nil
	})
	if err != nil {
		return nil, err
	}
	for _, seg := range segs {
		var moofOff int64
		var tfhd *mp4.Tfhd
		var haveDTS bool
		_, err := mp4.ReadBoxStructure(bytes.NewReader(seg), func(h *mp4.ReadHandle) (any, error) {
			t := h.BoxInfo.Type
			if t == mp4.BoxTypeMdat() {
				return nil, nil
			}
			switch t {
			case mp4.BoxTypeMoof(), mp4.BoxTypeTraf():
				if t == mp4.BoxTypeMoof() {
					moofOff = int64(h.BoxInfo.Offset)
				}
				return h.Expand()
			case mp4.BoxTypeTfhd(), mp4.BoxTypeTfdt(), mp4.BoxTypeTrun():
			default:
				return nil, nil
			}
			box, _, err := h.ReadPayload()
			if err != nil {
				return nil, err
			}
			switch b := box.(type) {
			case *mp4.Tfhd:
				tfhd = b
			case *mp4.Tfdt:
				dts = int64(b.GetBaseMediaDecodeTime())
				haveDTS = true
			case *mp4.Trun:
				if tfhd == nil || !haveDTS {
					return nil, fmt.Errorf("trun before tfhd/tfdt")
				}
				tx := trex[tfhd.TrackID]
				pos := moofOff + int64(b.DataOffset)
				for i, e := range b.Entries {
					dur, size, flags := tx.DefaultSampleDuration, tx.DefaultSampleSize, tx.DefaultSampleFlags
					if tfhd.CheckFlag(mp4.TfhdDefaultSampleDurationPresent) {
						dur = tfhd.DefaultSampleDuration
					}
					if tfhd.CheckFlag(mp4.TfhdDefaultSampleSizePresent) {
						size = tfhd.DefaultSampleSize
					}
					if tfhd.CheckFlag(mp4.TfhdDefaultSampleFlagsPresent) {
						flags = tfhd.DefaultSampleFlags
					}
					if i == 0 && b.CheckFlag(0x4) {
						flags = b.FirstSampleFlags
					}
					if b.CheckFlag(0x100) {
						dur = e.SampleDuration
					}
					if b.CheckFlag(0x200) {
						size = e.SampleSize
					}
					if b.CheckFlag(0x400) {
						flags = e.SampleFlags
					}
					tr.Samples = append(tr.Samples, Sample{
						Data: seg[pos : pos+int64(size)], DTS: dts, Dur: int64(dur),
						CTSOff: b.GetSampleCompositionTimeOffset(i), Sync: flags&0x10000 == 0,
					})
					pos += int64(size)
					dts += int64(dur)
				}
			}
			return nil, nil
		})
		if err != nil {
			return nil, err
		}
	}
	return tr, nil
}
