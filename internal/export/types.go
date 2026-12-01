// Package export packages a VOD channel's chosen Representations into one
// regular MP4 file (the Export of CONTEXT.md), without re-encoding.
//
// Inspect decides what can be exported and what the file would cost; Runner
// queues the work, writes the file next to its metadata and recovers after a
// crash. The sample sources are mp4mux.Tracks built from a TrackSource, one
// per kind of stored Representation: fMP4 (fmp4Source), decrypted in memory
// with the channel's DASH content keys where its init is encrypted, and
// MPEG-TS (tsSource), demuxed after any AES-128 decryption. Each is a new
// source and changes nothing else.
//
// The package never imports internal/channel: the channel adapter hands it a
// View of what is stored and the function that runs a job under the
// channel's locks.
package export

import "time"

// Reason codes. A Reason with any code other than CodeHoles cannot be
// overridden by the operator.
const (
	CodeNotVOD                = "not_vod"
	CodeChannelNotRunning     = "channel_not_running"
	CodeRepUnknown            = "rep_unknown"
	CodeRepMissingInPeriod    = "rep_missing_in_period"
	CodeRepAmbiguous          = "rep_ambiguous"
	CodeMissingKey            = "missing_key"
	CodePassthroughEncrypted  = "passthrough_encrypted"
	CodeUnsupportedScheme     = "unsupported_scheme"
	CodeHLSCENC               = "hls_cenc"
	CodeTSSampleAES           = "ts_sample_aes"
	CodeUnsupportedCodec      = "unsupported_codec"
	CodeCodecParamsDiffer     = "codec_params_differ"
	CodeDiscontinuityMismatch = "discontinuity_mismatch"
	CodeDiskInsufficient      = "disk_insufficient"
	CodeHoles                 = "holes"
)

// Failure codes of a job that are not Reasons.
const (
	CodeDiskFull           = "disk_full"
	CodeGatewayRestarted   = "gateway_restarted"
	CodeFileMissing        = "file_missing"
	CodeChannelStopped     = "channel_stopped"
	CodeIO                 = "io_error"
	CodeTimelineRegression = "timeline_regression"
	CodeInternal           = "internal"
	CodeMalformedMedia     = "malformed_media"
)

// Job states.
const (
	StateQueued    = "queued"
	StateRunning   = "running"
	StateCompleted = "completed"
	StateFailed    = "failed"
	StateCanceled  = "canceled"
)

// Selection is what the operator chose to export.
type Selection struct {
	VideoRep  string   `json:"video_rep"`
	AudioReps []string `json:"audio_reps"`
	// PeriodID limits the export to one Period; empty merges them all.
	PeriodID   string `json:"period_id,omitempty"`
	AllowHoles bool   `json:"allow_holes"`
}

// Reason says why a selection cannot be exported.
type Reason struct {
	Code     string `json:"code"`
	Detail   string `json:"detail,omitempty"`
	RepID    string `json:"rep_id,omitempty"`
	PeriodID string `json:"period_id,omitempty"`
}

// Range is a run of segment numbers, both ends included.
type Range struct {
	From uint64 `json:"from"`
	To   uint64 `json:"to"`
}

// Hole lists the segments one Representation lacks inside one Period, between
// the first and last number the index ever saw for it.
type Hole struct {
	RepID    string  `json:"rep_id"`
	PeriodID string  `json:"period_id"`
	Count    int     `json:"count"`
	Ranges   []Range `json:"ranges"`
}

// RepOption is one Representation the operator can choose from.
type RepOption struct {
	RepID string `json:"rep_id"`
	// Kind is "video", "audio", "text" or "unknown", from the init's handler (or
	// from the index for MPEG-TS, which has no init).
	Kind string `json:"kind"`
	// Format is "fmp4" or "ts".
	Format string `json:"format"`
	// Codec is the sample entry's four-character code, e.g. "avc1".
	Codec    string `json:"codec,omitempty"`
	Width    uint32 `json:"width,omitempty"`
	Height   uint32 `json:"height,omitempty"`
	Language string `json:"language,omitempty"`
	// Bytes and Segments count what is stored for it.
	Bytes     int64    `json:"bytes"`
	Segments  int      `json:"segments"`
	Periods   []string `json:"periods"`
	Encrypted bool     `json:"encrypted,omitempty"`
	// Muxed is true for a video Representation whose init also carries an
	// audio track. Choosing it brings that audio (the first audio track,
	// AudioCodec) unless a separate audio Representation is chosen too, which
	// replaces it.
	Muxed      bool   `json:"muxed,omitempty"`
	AudioCodec string `json:"audio_codec,omitempty"`
	// Selectable is false when choosing it would be refused; Problem is
	// then the first reason.
	Selectable bool    `json:"selectable"`
	Problem    *Reason `json:"problem,omitempty"`
}

// IncludedTrack is one track the exported file will hold.
type IncludedTrack struct {
	RepID    string `json:"rep_id"`
	Kind     string `json:"kind"`
	Codec    string `json:"codec,omitempty"`
	Language string `json:"language,omitempty"`
	// Embedded is true for the audio of a muxed video Representation, which
	// comes from that Representation's own init and segments.
	Embedded bool `json:"embedded,omitempty"`
}

// Preflight is the answer to "can this be exported, and what would it cost".
// It is the same value whether or not the selection is eligible.
type Preflight struct {
	// Eligible is true when Reasons is empty.
	Eligible bool `json:"eligible"`
	// Overridable is true when the only reason is CodeHoles, which the
	// operator may accept with allow_holes.
	Overridable bool     `json:"overridable"`
	Reasons     []Reason `json:"reasons"`
	// Holes lists the missing segments of the selected Representations,
	// whether or not they are allowed.
	Holes []Hole `json:"holes,omitempty"`
	// Included lists the tracks the selection puts in the file, video first.
	Included []IncludedTrack `json:"included"`
	Options  []RepOption     `json:"options"`
	Periods  []string        `json:"periods"`
	// Default is the selection to start from: the highest quality video and
	// the preferred audio.
	Default Selection `json:"default"`
	// Selection is the selection that was evaluated (Default when none was
	// given).
	Selection Selection `json:"selection"`
	// EstimatedBytes is the size the selected segments add up to, an upper
	// bound of the file.
	EstimatedBytes int64 `json:"estimated_bytes"`
	// FreeBytes is the free space of the data directory; zero when unknown.
	FreeBytes uint64 `json:"free_bytes,omitempty"`

	plan *buildPlan
}

// Progress is how much of the file a running job has written.
type Progress struct {
	DoneBytes  int64 `json:"done_bytes"`
	TotalBytes int64 `json:"total_bytes"`
}

// Failure is why a job did not produce its file.
type Failure struct {
	Code    string   `json:"code"`
	Detail  string   `json:"detail,omitempty"`
	Reasons []Reason `json:"reasons,omitempty"`
}

// Job is one Export, as persisted in exports/{id}.json and as the API
// reports it.
type Job struct {
	ID        string    `json:"id"`
	ChannelID string    `json:"channel_id"`
	State     string    `json:"state"`
	Selection Selection `json:"selection"`
	// Filename is the name the download suggests.
	Filename       string     `json:"filename"`
	EstimatedBytes int64      `json:"estimated_bytes"`
	SizeBytes      int64      `json:"size_bytes,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	StartedAt      *time.Time `json:"started_at,omitempty"`
	FinishedAt     *time.Time `json:"finished_at,omitempty"`
	Error          *Failure   `json:"error,omitempty"`
	// Orphaned: the channel it was made from was deleted. It stays listed and
	// downloadable, but is never a channel's latest Export, even for a channel
	// later created under the same ID.
	Orphaned bool `json:"orphaned,omitempty"`
	// Progress is in memory only: present while the job runs (and after, in
	// the process that ran it), never stored.
	Progress *Progress `json:"progress,omitempty"`
}

// Active reports whether the job is queued or running.
func (j Job) Active() bool { return j.State == StateQueued || j.State == StateRunning }
