package pipeline

import (
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/metrics"
	"github.com/a840817a/sluice/internal/queue"
	"github.com/a840817a/sluice/internal/store"
)

// Stages at which Intake.Store can give up on a segment. They are the stage
// names progress records errors under.
const (
	StageInit     = "init"
	StageDecrypt  = "decrypt"
	StageValidate = "validate"
	StageWrite    = "write"
)

// Outcome is what became of one fetched segment.
type Outcome struct {
	// Stored reports that the segment is on disk and committed to the index.
	Stored bool
	// New reports that the commit tracked a segment number the index did not
	// already hold. The HLS backfill path legitimately fetches a segment that
	// is still in flight, so a stored segment is not always a new one.
	New bool
	// Published is how many segments the commit made visible, this one and
	// any it released from the A/V barrier.
	Published int
	// Bytes is the size of what was stored: the cleartext, for a segment
	// decrypted during ingest.
	Bytes int
	// Stage and Err say where and why a segment that was not stored was
	// given up on. Retry reports that the failure was the gateway's own and
	// the segment is worth fetching again.
	Stage string
	Err   error
	Retry bool
}

// Intake turns a fetched segment into a stored one: it decrypts it when the
// channel decrypts on ingest, validates it, writes it and its init segment,
// works out its timing, records what the file cannot tell a restart, commits
// it to the channel index, and deletes the files of what the index let go.
//
// Its rules depend on one another, which is why they sit together: a segment
// is validated only after it is decrypted, ciphertext can only be checked for
// length, a segment decrypted on ingest carries no key material, timing uses
// the track timescale from the init segment's mdhd box, and the sidecar record
// is written before the commit makes the segment visible.
//
// An Intake is not safe for concurrent use; a Processor drives it from one
// goroutine.
type Intake struct {
	cfg       config.Config
	channelID string
	ci        *index.ChannelIndex
	// inits says whether a segment's init is usable, and its timescale, and
	// holds the channel's protection.
	inits *initPreparer
	// sidecarAppends counts metadata records written per representation since
	// that representation's file was last compacted.
	sidecarAppends map[string]int
	// usage is told of the segment files expiry removes. Nil is valid and
	// means "tell no one".
	usage Usage
}

func newIntake(cfg config.Config, channelID string, ci *index.ChannelIndex, inits *initPreparer) *Intake {
	return &Intake{
		cfg:            cfg,
		channelID:      channelID,
		ci:             ci,
		inits:          inits,
		sidecarAppends: make(map[string]int),
	}
}

// Store stores task's segment, fetched as data. ctx roots the content-key
// requests the channel's protection makes for it.
func (in *Intake) Store(ctx context.Context, task *queue.SegmentTask, data []byte) Outcome {
	// The channel's protection decrypts before anything inspects the bytes, so
	// that structural validation runs on real media rather than ciphertext.
	// keyed reports that what is stored is still ciphertext.
	data, keyed, err := in.inits.protection.Segment(ctx, task, data)
	if err != nil {
		slog.Warn("segment decryption failed",
			"rep", task.RepID,
			"seg", task.SegNo,
			"err", err,
		)
		return Outcome{Stage: StageDecrypt, Err: err}
	}

	// Validate the media segment and establish its start time.
	//
	// fMP4 carries authoritative timing in its tfdt box. Every other format
	// has none, so its start time is computed by the source from the
	// playlist's EXTINF durations and arrives on the task. Validation of
	// ciphertext checks length only: a sync-byte check would reject every
	// valid encrypted segment.
	startPTS, err := task.Format.Validate(data, keyed)
	if err != nil {
		slog.Warn("segment validation failed",
			"rep", task.RepID,
			"seg", task.SegNo,
			"format", task.Format,
			"err", err,
		)
		return Outcome{Stage: StageValidate, Err: err}
	}
	if !task.Format.TimedByContainer() {
		startPTS = task.StartPTS
	}

	// No fMP4 media reaches its final path until its init is usable. The
	// processor prepares it before handing the segment over; a direct caller
	// gets StageInit until the init is on disk.
	var initTimescale uint32
	if task.Format.NeedsInit() {
		ts, err := in.inits.timescale(in.location(task).InitPath())
		if err != nil {
			return Outcome{Stage: StageInit, Err: err, Retry: true}
		}
		initTimescale = ts
	}

	// Write media segment atomically to disk (timed for metrics).
	// Non-fMP4 segments keep their native extension so they are served untouched.
	writeStart := time.Now()
	segPath, err := in.location(task).WriteSegment(task.SegNo, task.Format.Ext(), data)
	if err != nil {
		slog.Warn("segment write failed, requeueing", "path", segPath, "err", err)
		return Outcome{Stage: StageWrite, Err: err, Retry: true}
	}
	metrics.SegmentWriteDuration.Observe(time.Since(writeStart).Seconds())

	// fMP4 uses the validated init timescale. TS/WebVTT use task timing.
	// This matters when the SegmentTemplate omits timescale (defaulting to 1 per
	// spec) but the track's BaseMediaDecodeTime is in a different timescale (e.g.
	// 48000 for audio, 90000 for video), which would cause A/V barrier to fail.
	trackTS := task.Timescale
	if initTimescale != 0 {
		trackTS = initTimescale
	}

	// Compute EndPTS: convert the SegmentTemplate duration (in SegmentTemplate
	// timescale units) to the track timescale so StartSec/EndSec are in seconds.
	endPTS := int64(0)
	if task.Duration > 0 && task.Timescale > 0 && trackTS > 0 {
		segSec := float64(task.Duration) / float64(task.Timescale)
		endPTS = startPTS + int64(segSec*float64(trackTS))
	}

	// MPEG-TS and WebVTT segments are self-contained: there is no initialization
	// segment, so the path stays empty and the init endpoint correctly 404s.
	initPath := ""
	if task.Format.NeedsInit() {
		initPath = in.location(task).InitPath()
	}
	seg := index.SegmentState{
		SegNo:         task.SegNo,
		StartPTS:      startPTS,
		EndPTS:        endPTS,
		Timescale:     trackTS,
		Path:          segPath,
		InitPath:      initPath,
		Discontinuity: task.Discontinuity,
	}
	// Key material is recorded only when the bytes on disk are still encrypted,
	// so the outbound playlist can re-advertise EXT-X-KEY. A segment decrypted
	// during ingest is cleartext and must carry none.
	if keyed {
		seg.KeyURI = task.KeyURI
		seg.IV = task.IV
	}
	// Persist what the segment file itself cannot tell us, so the channel's DVR
	// window survives a restart. HLS opts in for every segment: MPEG-TS needs
	// its whole timing recorded, and even fMP4 (whose timing is in the tfdt box)
	// needs its discontinuity flag and key material preserved.
	if task.PersistMeta {
		in.persistSegmentMeta(task, seg)
	}

	// Then commit it to the channel index, which publishes what its policy
	// allows, so the record is appended before the segment is visible. Use
	// ASID as the AS key so multiple ASes of the same MediaType are distinct.
	committed := in.ci.Commit(index.RepRef{
		PeriodID: task.PeriodID, ASID: task.ASID, RepID: task.RepID, MediaType: task.MediaType,
	}, seg)

	// The index has expired what this commit pushed out of the window or the
	// ring; delete the files it reports, holding none of its locks.
	removeFiles(committed.Removed, in.usage)
	in.inits.protection.Stored(task, in.ci.RetainedSince)

	return Outcome{Stored: true, New: committed.New, Published: committed.Published, Bytes: len(data)}
}

// removeFiles deletes the segment files at paths. A file already gone is
// not an error; any other failure is logged and skipped. Each file it removes
// is reported to usage (which may be nil) with the size it had; a file whose
// size cannot be read is still removed, and just not reported.
func removeFiles(paths []string, usage Usage) {
	for _, path := range paths {
		var size int64
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
			size = info.Size()
		}
		err := os.Remove(path)
		if err != nil && !os.IsNotExist(err) {
			slog.Warn("cleanup: failed to remove expired segment",
				"path", path, "err", err)
			continue
		}
		if err == nil && size > 0 && usage != nil {
			usage.Lost(size)
		}
	}
}

// persistSegmentMeta appends this segment's metadata to its representation's
// sidecar, and occasionally compacts the file.
func (in *Intake) persistSegmentMeta(task *queue.SegmentTask, seg index.SegmentState) {
	loc := in.location(task)

	if err := loc.AppendRecord(index.RecordOf(seg)); err != nil {
		// Not fatal: the segment is already on disk and serving. Only restart
		// recovery degrades.
		slog.Warn("segment metadata append failed",
			"path", loc.SidecarPath(), "seg", seg.SegNo, "err", err)
		return
	}

	// The sidecar grows by one record per segment forever, so compact it
	// periodically. Records whose segment file has been expired off disk are
	// dropped, which keeps the file proportional to what is actually retained.
	key := task.RepKey()
	in.sidecarAppends[key]++
	if in.sidecarAppends[key] < sidecarCompactEvery {
		return
	}
	in.sidecarAppends[key] = 0

	// Keep a record only while its segment is still on disk, in whatever
	// format this representation stores.
	if err := loc.CompactRecords(); err != nil {
		slog.Warn("segment metadata compaction failed", "path", loc.SidecarPath(), "err", err)
	}
}

// location places task's representation under the gateway's data directory.
func (in *Intake) location(task *queue.SegmentTask) store.RepLocation {
	return store.RepLocation{
		DataDir: in.cfg.Store.DataDir, ChannelID: in.channelID,
		PeriodID: task.PeriodID, MediaType: task.MediaType, ASID: task.ASID, RepID: task.RepID,
	}
}
