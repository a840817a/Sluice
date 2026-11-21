package cenc

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"fmt"
	"slices"

	"github.com/a840817a/sluice/internal/mp4frag"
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
	frags, err := mp4frag.Read(seg, tp.trex)
	if err != nil {
		return err
	}

	var jobs []trafJob
	matched := false
	for _, moof := range frags.Moofs {
		var moofPssh []int
		for _, b := range moof.Kids {
			if b.Type == "pssh" {
				moofPssh = append(moofPssh, b.Start)
			}
		}
		protectedMoof := false
		for _, traf := range moof.Trafs {
			if traf.TrackID != tp.TrackID {
				continue
			}
			matched = true
			job, err := planTraf(seg, traf, tp, frags)
			if err != nil {
				return err
			}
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

// trex is the mvex defaults mp4frag.Read reads a traf of track id with:
// tp's own for its track, and for any other only the default sample size,
// which places the data of the traf after it.
func (tp TrackProtection) trex(id uint32) mp4frag.Trex {
	if id == tp.TrackID {
		return mp4frag.Trex{SampleDescriptionIndex: tp.DefaultSampleDescriptionIndex, Size: tp.DefaultSampleSize}
	}
	return mp4frag.Trex{Size: tp.OtherSampleSizes[id]}
}

// planTraf works out how the samples of one traf of tp's track are
// encrypted.
func planTraf(seg []byte, t mp4frag.Traf, tp TrackProtection, s mp4frag.Segment) (job trafJob, err error) {
	if !slices.Contains(tp.ProtectedEntries, t.SampleDescriptionIndex) {
		return job, nil // clear lead
	}
	samples := make([]sample, len(t.Samples))
	for i, smp := range t.Samples {
		samples[i] = sample{off: smp.Off, size: int(smp.Size)}
	}

	kids := t.Kids
	groups, seigBoxes, err := fragmentGroups(seg, kids, tp, len(samples))
	if err != nil {
		return job, fmt.Errorf("track %d fragment: %w", tp.TrackID, err)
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
			return job, fmt.Errorf("%w: track %d", ErrNoSampleEncryption, tp.TrackID)
		}
		return job, nil
	}
	if err := readSenc(seg, senc, piff, samples); err != nil {
		return job, err
	}
	for _, smp := range samples {
		if smp.prot.protected {
			if !s.InMdat(smp.off, smp.size) {
				return job, malformed("sample at %d (%d bytes) is outside mdat", smp.off, smp.size)
			}
			job.samples = append(job.samples, smp)
		}
	}

	job.retype = append(job.retype, senc.Start)
	for _, b := range kids {
		if b.Type == "saiz" || b.Type == "saio" {
			job.retype = append(job.retype, b.Start)
		}
	}
	return job, nil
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
