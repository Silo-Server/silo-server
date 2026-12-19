// Package processmetrics accounts for completed child processes at their
// existing owner's Wait boundary. It never starts, waits for, or reaps a child.
package processmetrics

import (
	"os"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Workload is a finite resource ownership category; never use paths, media
// identities, installation IDs, command arguments, or binary names as labels.
type Workload uint8

const (
	Transcode Workload = iota
	Remux
	Probe
	Plugin
	// Analysis is an ffmpeg run that decodes media for analysis features,
	// such as intro fingerprints and silence, through internal/mediasample.
	Analysis
	// Thumbnail is an ffmpeg run that extracts a still image, such as a
	// chapter thumbnail, through internal/mediasample.
	Thumbnail
	// Trickplay is an ffmpeg run that samples a file's keyframes into
	// seek-bar preview sheets, through internal/mediasample.
	Trickplay
)

func (w Workload) label() string {
	switch w {
	case Transcode:
		return "transcode"
	case Remux:
		return "remux"
	case Probe:
		return "probe"
	case Plugin:
		return "plugin"
	case Analysis:
		return "analysis"
	case Thumbnail:
		return "thumbnail"
	case Trickplay:
		return "trickplay"
	default:
		return "other"
	}
}

const workloadLabel = "workload"

var (
	exits   = promauto.NewCounterVec(prometheus.CounterOpts{Name: "silo_subprocess_exits_total", Help: "Observed child process completions or failures to start, by workload and bounded outcome."}, []string{workloadLabel, "outcome"})
	cpu     = promauto.NewCounterVec(prometheus.CounterOpts{Name: "silo_subprocess_cpu_seconds_total", Help: "CPU seconds reported by completed child processes at their owner's Wait boundary; excludes currently running processes."}, []string{workloadLabel, "mode"})
	peakRSS = promauto.NewHistogramVec(prometheus.HistogramOpts{Name: "silo_subprocess_peak_rss_bytes", Help: "Distribution of maximum resident bytes reported by individual completed child processes. Peaks are not current memory and must not be summed as concurrent usage.", Buckets: prometheus.ExponentialBuckets(1<<20, 4, 8)}, []string{workloadLabel})
)

// StartWatermark holds the parent process's memory high-water mark captured
// immediately after a child process has started. Carrying it to completion
// prevents subsequent parent memory growth from suppressing a measurable child
// peak on Linux.
type StartWatermark struct {
	captured  bool
	hwmKiB    int64
	available bool
}

// CaptureStartWatermark snapshots the parent process's high-water mark for a
// child that has just started. Call it immediately after cmd.Start returns nil.
// On non-Linux platforms it is a no-op.
func CaptureStartWatermark() StartWatermark {
	return captureStartWatermark()
}

// Record consumes a completed process state exactly once, after the existing
// owner has called Wait/Run/Output. A nil state records a failure to start and
// never invents CPU or memory measurements. The context error distinguishes
// owner cancellation from an unsuccessful exit.
func Record(workload Workload, state *os.ProcessState, waitErr, contextErr error) {
	RecordWithStartWatermark(workload, state, waitErr, contextErr, CaptureStartWatermark())
}

// RecordWithStartWatermark behaves like Record but compares Linux child peak
// RSS against a parent watermark captured right after Start.
func RecordWithStartWatermark(workload Workload, state *os.ProcessState, waitErr, contextErr error, start StartWatermark) {
	label := workload.label()
	outcome := "success"
	switch {
	case state == nil:
		outcome = "start_error"
	case waitErr != nil || !state.Success():
		outcome = "error"
		if contextErr != nil {
			outcome = "canceled"
		}
	}
	exits.WithLabelValues(label, outcome).Inc()
	if state == nil {
		return
	}
	cpu.WithLabelValues(label, "user").Add(state.UserTime().Seconds())
	cpu.WithLabelValues(label, "system").Add(state.SystemTime().Seconds())
	if !start.captured {
		start = CaptureStartWatermark()
	}
	if rss, ok := maximumRSSWithStart(state, start); ok {
		peakRSS.WithLabelValues(label).Observe(rss)
	}
}
