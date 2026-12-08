// Package metrics provides Prometheus metrics for the DASH gateway.
package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	// SegmentsFetched counts completed segment fetches, labelled by channel and
	// result status ("ok", "error", "write_error").
	SegmentsFetched = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mpd_segments_fetched_total",
		Help: "Total number of segment fetch attempts, by channel and status.",
	}, []string{"channel", "status"})

	// SegmentsPublished counts segments that passed the A/V barrier and were
	// published, labelled by channel and media type.
	SegmentsPublished = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mpd_segments_published_total",
		Help: "Total number of segments published through the A/V barrier.",
	}, []string{"channel", "media_type"})

	// BrokerDepth tracks the current task queue depth per channel.
	BrokerDepth = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "mpd_broker_queue_depth",
		Help: "Current number of tasks in the broker queue.",
	}, []string{"channel"})

	// SegmentWriteDuration measures disk write latency for media segments.
	SegmentWriteDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "mpd_segment_write_duration_seconds",
		Help:    "Latency of atomic segment writes to disk.",
		Buckets: prometheus.DefBuckets,
	})

	// ChannelDiskBytes is the size of a configured channel's directory, as
	// the last walk and the segments written and removed since measured it.
	// kind is "data" for everything but the Exports, "exports" for them.
	ChannelDiskBytes = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "mpd_channel_disk_bytes",
		Help: "Bytes a channel's directory holds on disk, by kind (data or exports).",
	}, []string{"channel", "kind"})

	// DataDirFreeBytes is what an unprivileged writer can still allocate on
	// the filesystem that holds data_dir. It keeps its last value while the
	// space is unknown.
	DataDirFreeBytes = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "mpd_data_dir_free_bytes",
		Help: "Bytes still available on the filesystem that holds the data directory.",
	})

	// DataDirTotalBytes is the size of the filesystem that holds data_dir.
	DataDirTotalBytes = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "mpd_data_dir_total_bytes",
		Help: "Size in bytes of the filesystem that holds the data directory.",
	})

	// DataDirLowSpaceState is where the data directory's free space stands
	// against the low-space levels: 0 ok, 1 warn, 2 ingest held.
	DataDirLowSpaceState = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "mpd_data_dir_low_space_state",
		Help: "Free-space state of the data directory: 0 ok, 1 below the warn level, 2 below the stop level (ingest held).",
	})

	// DataDirLowSpaceThresholdBytes holds the two levels, 0 for one that is
	// turned off.
	DataDirLowSpaceThresholdBytes = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "mpd_data_dir_low_space_threshold_bytes",
		Help: "Free bytes below which the data directory is in the warn or stop state; 0 when that level is off.",
	}, []string{"level"})
)
