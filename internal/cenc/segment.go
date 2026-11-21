package cenc

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"fmt"
	"slices"
)

// Retyped boxes become free boxes of the same size, so nothing after them
// moves. See ADR-0010.
const freeType = "free"

type subsample struct {
	clear, protected int
}

// sample is one sample of a protected track: where its bytes are and how to
// decrypt them.
type sample struct {
	off, size int
	iv        []byte
	subs      []subsample // nil: the whole sample is protected
	prot      protection
}

// protection is how one sample is encrypted: tenc's defaults, or those of
// the seig entry it is mapped to.
type protection struct {
	protected   bool
	ivSize      int
	constantIV  []byte
	kid         KID
	crypt, skip int
}

func (tp TrackProtection) protection() protection {
	return protection{protected: tp.IsProtected, ivSize: int(tp.PerSampleIVSize), constantIV: tp.ConstantIV,
		kid: tp.KID, crypt: int(tp.CryptBlocks), skip: int(tp.SkipBlocks)}
}

func (e *SeigEntry) protection() protection {
	return protection{protected: e.IsProtected, ivSize: int(e.PerSampleIVSize), constantIV: e.ConstantIV,
		kid: e.KID, crypt: int(e.CryptBlocks), skip: int(e.SkipBlocks)}
}

// trafJob is what decrypting one track fragment takes. It is built in full
// before any byte changes, so a malformed segment is never half-decrypted.
type trafJob struct {
	samples []sample // only the protected ones
	retype  []int    // offsets of box headers whose type becomes free
}

// DecryptSegment decrypts, in place, every fragment of track tp.TrackID in a
// media segment, taking each sample's key from keys by the KID its seig
// sample group or tenc gives it. Sample bytes are decrypted where they lie;
// senc, saiz, saio, pssh and seig sgpd and sbgp boxes are retyped to free.
// The segment's length and the size and position of every box stay the same.
//
// A fragment whose sample description is not one of tp.ProtectedEntries is a
// clear lead and is left untouched, as is a sample whose seig entry marks it
// clear. When keys holds no key for a KID a sample needs, the error is a
// *MissingKeyError naming every such KID. On any error the segment is left as
// it was. A wrong key is not detected: the samples decrypt to different bytes
// and no error is returned.
func DecryptSegment(seg []byte, tp TrackProtection, keys KeyLookup) error {
	top, err := boxes(seg, 0, len(seg))
	if err != nil {
		return err
	}
	var mdats [][2]int
	for _, b := range top {
		if b.Type == "mdat" {
			mdats = append(mdats, [2]int{b.Body, b.End})
		}
	}

	var jobs []trafJob
	matched := false
	for _, moof := range top {
		if moof.Type != "moof" {
			continue
		}
		kids, err := children(seg, moof, 0)
		if err != nil {
			return err
		}
		var moofPssh []int
		protectedMoof := false
		prevEnd := -1 // end of the previous traf's data, for an implicit base
		for i, traf := range kids {
			if traf.Type == "pssh" {
				moofPssh = append(moofPssh, traf.Start)
			}
			if traf.Type != "traf" {
				continue
			}
			job, end, ours, err := planTraf(seg, moof, traf, i == firstTraf(kids), prevEnd, tp, mdats)
			if err != nil {
				return err
			}
			prevEnd = end
			if !ours {
				continue
			}
			matched = true
			if len(job.retype) > 0 {
				protectedMoof = true
				jobs = append(jobs, job)
			}
		}
		if protectedMoof {
			jobs = append(jobs, trafJob{retype: moofPssh})
		}
	}
	if !matched {
		return malformed("no track fragment for track %d", tp.TrackID)
	}

	// Every key is found before any byte changes.
	blocks := make(map[KID]cipher.Block)
	var missing []KID
	for _, job := range jobs {
		for _, s := range job.samples {
			kid := s.prot.kid
			if _, ok := blocks[kid]; ok || slices.Contains(missing, kid) {
				continue
			}
			key, ok := keys(kid)
			if !ok {
				missing = append(missing, kid)
				continue
			}
			if blocks[kid], err = aes.NewCipher(key[:]); err != nil {
				return err
			}
		}
	}
	if len(missing) > 0 {
		slices.SortFunc(missing, func(a, b KID) int { return bytes.Compare(a[:], b[:]) })
		return &MissingKeyError{KIDs: missing}
	}

	for _, job := range jobs {
		for _, s := range job.samples {
			buf := seg[s.off : s.off+s.size]
			if tp.Scheme == SchemeCBCS {
				decryptCBCS(blocks[s.prot.kid], s, buf, s.prot.crypt, s.prot.skip)
			} else {
				decryptCENC(blocks[s.prot.kid], s, buf)
			}
		}
		for _, off := range job.retype {
			copy(seg[off+4:off+8], freeType)
		}
	}
	return nil
}

// firstTraf returns the index of the first traf in a moof's children.
func firstTraf(kids []box) int {
	for i, b := range kids {
		if b.Type == "traf" {
			return i
		}
	}
	return -1
}

type tfhd struct {
	trackID     uint32
	flags       uint32
	base        uint64
	sdi         uint32
	defaultSize uint32
}

func readTfhd(data []byte, b box) (tfhd, error) {
	var h tfhd
	_, flags, err := fullHeader(data, b)
	if err != nil {
		return h, err
	}
	h.flags = flags
	r := newReader(data, b.Body+4, b.End)
	h.trackID = r.U32()
	if flags&0x1 != 0 {
		h.base = r.U64()
	}
	if flags&0x2 != 0 {
		h.sdi = r.U32()
	}
	if flags&0x8 != 0 {
		r.U32()
	}
	if flags&0x10 != 0 {
		h.defaultSize = r.U32()
	}
	return h, r.Err
}

// planTraf works out where one traf's samples are and how they are
// encrypted. end is where its data ends, for the next traf's implicit base.
// ours reports whether the traf belongs to tp's track.
func planTraf(seg []byte, moof, traf box, first bool, prevEnd int, tp TrackProtection, mdats [][2]int) (job trafJob, end int, ours bool, err error) {
	kids, err := children(seg, traf, 0)
	if err != nil {
		return job, 0, false, err
	}
	hb, ok := child(kids, "tfhd")
	if !ok {
		return job, 0, false, malformed("traf without tfhd")
	}
	h, err := readTfhd(seg, hb)
	if err != nil {
		return job, 0, false, err
	}
	ours = h.trackID == tp.TrackID

	// Locate the samples. Base offsets are taken relative to the segment.
	base := -1
	switch {
	case h.flags&0x1 != 0:
		if h.base > uint64(len(seg)) {
			return job, 0, ours, malformed("base_data_offset %d past segment end", h.base)
		}
		base = int(h.base)
	case h.flags&0x20000 != 0 || first:
		base = moof.Start
	default:
		base = prevEnd
	}
	defaultSize := tp.DefaultSampleSize
	if h.flags&0x10 != 0 {
		defaultSize = h.defaultSize
	}
	var samples []sample
	pos := base
	for _, b := range kids {
		if b.Type != "trun" {
			continue
		}
		if pos, err = readTrun(seg, b, base, pos, defaultSize, &samples); err != nil {
			return job, 0, ours, err
		}
	}
	end = pos
	if !ours {
		return job, end, false, nil
	}
	if base < 0 && len(samples) > 0 {
		return job, 0, true, malformed("cannot locate the data of track %d", tp.TrackID)
	}

	sdi := tp.DefaultSampleDescriptionIndex
	if h.flags&0x2 != 0 {
		sdi = h.sdi
	}
	if sdi == 0 {
		sdi = 1
	}
	if !slices.Contains(tp.ProtectedEntries, sdi) {
		return job, end, true, nil // clear lead
	}

	groups, seigBoxes, err := fragmentGroups(seg, kids, tp, len(samples))
	if err != nil {
		return job, 0, true, fmt.Errorf("track %d fragment: %w", tp.TrackID, err)
	}
	anyProtected := false
	for i := range samples {
		if groups[i] != nil {
			samples[i].prot = groups[i].protection()
		} else {
			samples[i].prot = tp.protection()
		}
		anyProtected = anyProtected || samples[i].prot.protected
	}
	job.retype = seigBoxes

	senc, piff, found := findSenc(seg, kids)
	if !found {
		if anyProtected {
			return job, 0, true, fmt.Errorf("%w: track %d", ErrNoSampleEncryption, tp.TrackID)
		}
		return job, end, true, nil
	}
	if err := readSenc(seg, senc, piff, samples); err != nil {
		return job, 0, true, err
	}
	for _, s := range samples {
		if s.prot.protected {
			if !inside(mdats, s.off, s.size) {
				return job, 0, true, malformed("sample at %d (%d bytes) is outside mdat", s.off, s.size)
			}
			job.samples = append(job.samples, s)
		}
	}

	job.retype = append(job.retype, senc.Start)
	for _, b := range kids {
		if b.Type == "saiz" || b.Type == "saio" {
			job.retype = append(job.retype, b.Start)
		}
	}
	return job, end, true, nil
}

// readTrun appends a trun's samples. pos is where the previous trun's data
// ended; it is used when this trun has no data_offset.
func readTrun(data []byte, b box, base, pos int, defaultSize uint32, out *[]sample) (int, error) {
	_, flags, err := fullHeader(data, b)
	if err != nil {
		return 0, err
	}
	r := newReader(data, b.Body+4, b.End)
	count := r.U32()
	if flags&0x1 != 0 {
		if base < 0 {
			return 0, malformed("trun data_offset without a base")
		}
		pos = base + int(int32(r.U32()))
	}
	if flags&0x4 != 0 {
		r.U32()
	}
	if r.Err != nil {
		return 0, r.Err
	}
	per := 0
	for _, f := range []uint32{0x100, 0x200, 0x400, 0x800} {
		if flags&f != 0 {
			per += 4
		}
	}
	if uint64(count) > uint64(len(data)) || uint64(count)*uint64(per) > uint64(r.End-r.Off) {
		return 0, malformed("trun sample count %d runs past the box", count)
	}
	for range count {
		if flags&0x100 != 0 {
			r.U32()
		}
		size := defaultSize
		if flags&0x200 != 0 {
			size = r.U32()
		}
		if flags&0x400 != 0 {
			r.U32()
		}
		if flags&0x800 != 0 {
			r.U32()
		}
		if pos < 0 || uint64(size) > uint64(len(data)) || pos > len(data)-int(size) {
			return 0, malformed("sample of %d bytes at %d runs past the segment", size, pos)
		}
		*out = append(*out, sample{off: pos, size: int(size)})
		pos += int(size)
	}
	return pos, r.Err
}

func findSenc(data []byte, kids []box) (b box, piff, ok bool) {
	for _, k := range kids {
		if k.Type == "senc" {
			return k, false, true
		}
		if k.Type == "uuid" && k.Usertype(data) == piffSencUUID {
			return k, true, true
		}
	}
	return box{}, false, false
}

// readSenc fills each sample's IV and subsamples from a senc (or PIFF senc).
// Each sample's IV is as long as its own protection says, unless a PIFF senc
// overrides the size for all of them.
func readSenc(data []byte, b box, piff bool, samples []sample) error {
	_, flags, err := fullHeader(data, b)
	if err != nil {
		return err
	}
	r := newReader(data, b.Body+4, b.End)
	override := -1
	if piff && flags&0x1 != 0 {
		r.Take(3) // AlgorithmID
		override = int(r.U8())
		r.Take(16) // KID
	}
	count := r.U32()
	if r.Err != nil {
		return r.Err
	}
	if int(count) != len(samples) {
		return malformed("senc has %d samples, trun has %d", count, len(samples))
	}
	for i := range samples {
		s := &samples[i]
		ivSize := s.prot.ivSize
		if override >= 0 {
			ivSize = override
		}
		if ivSize > 0 {
			s.iv = r.Take(ivSize)
		} else {
			s.iv = s.prot.constantIV
		}
		if flags&0x2 == 0 {
			continue
		}
		n := int(r.U16())
		total := 0
		for range n {
			c, p := int(r.U16()), int(r.U32())
			s.subs = append(s.subs, subsample{clear: c, protected: p})
			total += c + p
		}
		if r.Err != nil {
			return malformed("senc truncated at sample %d", i)
		}
		if total != s.size {
			return malformed("sample %d subsamples cover %d of %d bytes", i, total, s.size)
		}
	}
	if r.Err != nil {
		return malformed("senc truncated")
	}
	if r.Off != r.End {
		return malformed("senc has %d bytes left over: IV sizes do not match", r.End-r.Off)
	}
	return nil
}

func inside(ranges [][2]int, off, size int) bool {
	for _, m := range ranges {
		if off >= m[0] && off+size <= m[1] {
			return true
		}
	}
	return false
}

// iv16 widens an 8-byte IV with zeros on the right, as both schemes specify.
func iv16(iv []byte) []byte {
	out := make([]byte, 16)
	copy(out, iv)
	return out
}

// protectedRanges calls fn with each protected byte range of a sample.
func protectedRanges(s sample, buf []byte, fn func([]byte)) {
	if s.subs == nil {
		fn(buf)
		return
	}
	pos := 0
	for _, sub := range s.subs {
		pos += sub.clear
		fn(buf[pos : pos+sub.protected])
		pos += sub.protected
	}
}

// decryptCENC runs one AES-CTR keystream through the protected bytes of a
// sample: the counter carries on from one subsample to the next.
func decryptCENC(block cipher.Block, s sample, buf []byte) {
	ctr := cipher.NewCTR(block, iv16(s.iv))
	protectedRanges(s, buf, func(p []byte) { ctr.XORKeyStream(p, p) })
}

// decryptCBCS decrypts each protected range with AES-CBC, restarting from the
// sample's IV for every subsample. Within a range the pattern decrypts crypt
// blocks and skips skip blocks; a trailing partial block is clear. A 0:0
// pattern means every whole block is encrypted.
func decryptCBCS(block cipher.Block, s sample, buf []byte, crypt, skip int) {
	if crypt == 0 && skip == 0 {
		crypt = 1
	}
	iv := iv16(s.iv)
	protectedRanges(s, buf, func(p []byte) {
		cbc := cipher.NewCBCDecrypter(block, iv)
		for pos := 0; len(p)-pos >= aes.BlockSize; pos += skip * aes.BlockSize {
			n := min(crypt*aes.BlockSize, (len(p)-pos)/aes.BlockSize*aes.BlockSize)
			cbc.CryptBlocks(p[pos:pos+n], p[pos:pos+n])
			pos += n
		}
	})
}
