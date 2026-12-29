package scanbench

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// SchemaVersion is the JSON report format version emitted by scanbench.
const SchemaVersion = 1

const (
	kindMovies      = "movies"
	kindSeries      = "series"
	kindMovie       = "movie"
	providerTMDB    = "tmdb"
	defaultFFmpeg   = "ffmpeg"
	defaultFFprobe  = "ffprobe"
	pgMaintenanceDB = "postgres"
)

// ReportKind identifies which benchmark subcommand produced a Report.
type ReportKind string

const (
	ReportKindMatch    ReportKind = "match"
	ReportKindPipeline ReportKind = "pipeline"
	ReportKindLive     ReportKind = "live"
)

// HostInfo records non-identifying hardware and toolchain details for comparing
// reports across runs.
type HostInfo struct {
	OS        string `json:"os"`
	Arch      string `json:"arch"`
	NumCPU    int    `json:"num_cpu"`         // cores this process may use
	Cores     int    `json:"cores,omitempty"` // cores the load average covers
	GoVersion string `json:"go_version"`
}

// Report is the versioned top-level JSON artifact produced by scanbench.
type Report struct {
	SchemaVersion int             `json:"schema_version"`
	Kind          ReportKind      `json:"kind"`
	Label         string          `json:"label,omitempty"`
	Revision      string          `json:"revision,omitempty"`
	Dirty         bool            `json:"dirty,omitempty"`
	Harness       string          `json:"harness,omitempty"`
	StartedAt     time.Time       `json:"started_at"`
	FinishedAt    time.Time       `json:"finished_at"`
	Host          HostInfo        `json:"host"`
	Notes         []string        `json:"notes,omitempty"`
	Match         *MatchReport    `json:"match,omitempty"`
	Pipeline      *PipelineReport `json:"pipeline,omitempty"`
	Live          *LiveReport     `json:"live,omitempty"`
}

// buildRevision and harnessID are set with -ldflags -X when one harness is built
// into several revisions of the server: the revision under test, and a hash of
// the harness, which must be the same on both sides of a comparison.
var buildRevision, harnessID string

// NewReport initializes a Report envelope with current host and git metadata.
func NewReport(kind ReportKind, label string, startedAt time.Time) *Report {
	rev, dirty := buildRevision, false
	if rev == "" {
		rev, dirty = detectGitState()
	}
	return &Report{
		SchemaVersion: SchemaVersion,
		Kind:          kind,
		Label:         strings.TrimSpace(label),
		Revision:      rev,
		Dirty:         dirty,
		Harness:       harnessID,
		StartedAt:     startedAt.UTC(),
		Host: HostInfo{
			OS:        runtime.GOOS,
			Arch:      runtime.GOARCH,
			NumCPU:    runtime.NumCPU(),
			Cores:     machineCores(),
			GoVersion: runtime.Version(),
		},
	}
}

func detectGitState() (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	revBytes, err := exec.CommandContext(ctx, "git", "rev-parse", "--short=10", "HEAD").Output()
	if err != nil {
		return "", false
	}
	rev := strings.TrimSpace(string(revBytes))
	statusBytes, err := exec.CommandContext(ctx, "git", "status", "--porcelain").Output()
	if err != nil {
		return rev, false
	}
	return rev, len(strings.TrimSpace(string(statusBytes))) > 0
}

// WriteReport encodes report as indented JSON to path (creating parent
// directories as needed), or to os.Stdout when path is empty or "-".
func WriteReport(path string, report *Report) error {
	if report == nil {
		return errors.New("report is nil")
	}
	if report.FinishedAt.IsZero() {
		report.FinishedAt = time.Now().UTC()
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal report: %w", err)
	}
	data = append(data, '\n')
	if path == "" || path == "-" {
		_, err = os.Stdout.Write(data)
		return err
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return fmt.Errorf("create report directory: %w", err)
		}
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write report %s: %w", path, err)
	}
	return nil
}

// LoadReport reads and validates a JSON report from path.
func LoadReport(path string) (*Report, error) {
	data, err := os.ReadFile(path) //nolint:gosec // CLI report path supplied by operator.
	if err != nil {
		return nil, fmt.Errorf("read report %s: %w", path, err)
	}
	var report Report
	if err := json.Unmarshal(data, &report); err != nil {
		return nil, fmt.Errorf("parse report %s: %w", path, err)
	}
	if report.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("unsupported report schema_version %d in %s (want %d)", report.SchemaVersion, path, SchemaVersion)
	}
	return &report, nil
}
