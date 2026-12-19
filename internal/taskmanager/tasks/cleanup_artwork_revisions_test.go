package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/metadata"
)

type fakeArtworkRevisionGCRunner struct {
	stats metadata.ArtworkRevisionGCStats
	err   error
}

func (f *fakeArtworkRevisionGCRunner) Run(_ context.Context) (metadata.ArtworkRevisionGCStats, error) {
	return f.stats, f.err
}

type cleanupArtworkRevisionsProgress struct {
	reports []string
	result  json.RawMessage
}

func (p *cleanupArtworkRevisionsProgress) Report(_ float64, message string) {
	p.reports = append(p.reports, message)
}

func (p *cleanupArtworkRevisionsProgress) SetResultData(data json.RawMessage) {
	p.result = append(p.result[:0], data...)
}

func TestCleanupArtworkRevisionsTaskLogsSafeReasonOnPathErrorWithCancelledRetry(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	const sentinelPath = "/private/host-mount/sentinel-secret-path/original.webp"
	pathErr := &fs.PathError{
		Op:   "removeat",
		Path: sentinelPath,
		Err:  fs.ErrPermission,
	}
	runner := &fakeArtworkRevisionGCRunner{
		stats: metadata.ArtworkRevisionGCStats{Claimed: 2, Retried: 2},
		err:   errors.Join(pathErr, context.Canceled),
	}
	progress := &cleanupArtworkRevisionsProgress{}

	err := NewCleanupArtworkRevisionsTask(runner).Execute(context.Background(), progress)
	if !errors.Is(err, pathErr) || !errors.Is(err, context.Canceled) {
		t.Fatalf("Execute error = %v, want path error and cancellation", err)
	}
	if !strings.Contains(err.Error(), "cleaning artwork revisions:") {
		t.Fatalf("Execute error = %q, want wrapped context", err.Error())
	}

	var stats metadata.ArtworkRevisionGCStats
	if unmarshalErr := json.Unmarshal(progress.result, &stats); unmarshalErr != nil {
		t.Fatalf("unmarshal result data: %v", unmarshalErr)
	}
	if stats.Claimed != 2 || stats.Retried != 2 {
		t.Fatalf("stats = %+v, want claimed=2 retried=2", stats)
	}

	line := strings.TrimSpace(buf.String())
	if line == "" {
		t.Fatal("expected WARN log entry on failure, got none")
	}
	if strings.Contains(line, sentinelPath) || strings.Contains(line, "sentinel-secret-path") {
		t.Fatalf("log entry leaked sentinel path: %s", line)
	}
	var entry map[string]any
	if unmarshalErr := json.Unmarshal([]byte(line), &entry); unmarshalErr != nil {
		t.Fatalf("unmarshal log entry %q: %v", line, unmarshalErr)
	}
	if entry["level"] != "WARN" {
		t.Fatalf("log level = %v, want WARN", entry["level"])
	}
	if entry["component"] != "taskmanager" {
		t.Fatalf("log component = %v, want taskmanager", entry["component"])
	}
	if entry["task"] != "cleanup_artwork_revisions" {
		t.Fatalf("log task = %v, want cleanup_artwork_revisions", entry["task"])
	}
	if entry["reason"] != "permission denied" {
		t.Fatalf("log reason = %v, want permission denied", entry["reason"])
	}
	if _, hasRawErr := entry["error"]; hasRawErr {
		t.Fatalf("log entry should not include raw error field: %s", line)
	}
	if len(progress.reports) == 0 || progress.reports[len(progress.reports)-1] != "Artwork revision cleanup failed" {
		t.Fatalf("reports = %v, want final failure report", progress.reports)
	}
}

func TestCleanupArtworkRevisionsTaskSuppressesFailureDiagnosticOnCancel(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	runner := &fakeArtworkRevisionGCRunner{
		stats: metadata.ArtworkRevisionGCStats{Claimed: 1},
		err:   context.Canceled,
	}
	progress := &cleanupArtworkRevisionsProgress{}

	err := NewCleanupArtworkRevisionsTask(runner).Execute(context.Background(), progress)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Execute error = %v, want context.Canceled", err)
	}
	if buf.Len() != 0 {
		t.Fatalf("expected no WARN logs on cancellation, got %q", buf.String())
	}
	for _, r := range progress.reports {
		if strings.Contains(r, "failed") {
			t.Fatalf("unexpected failure progress report on cancellation: %v", progress.reports)
		}
	}
}

func TestCleanupArtworkRevisionsTaskSuccessDoesNotWarn(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	runner := &fakeArtworkRevisionGCRunner{
		stats: metadata.ArtworkRevisionGCStats{Claimed: 3, Deleted: 2, Referenced: 1},
	}
	progress := &cleanupArtworkRevisionsProgress{}

	if err := NewCleanupArtworkRevisionsTask(runner).Execute(context.Background(), progress); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if buf.Len() != 0 {
		t.Fatalf("expected no WARN logs on success, got %q", buf.String())
	}
}

func TestCleanupArtworkRevisionsTaskNilRunner(t *testing.T) {
	progress := &cleanupArtworkRevisionsProgress{}
	if err := NewCleanupArtworkRevisionsTask(nil).Execute(context.Background(), progress); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(progress.reports) == 0 || !strings.Contains(progress.reports[len(progress.reports)-1], "not configured") {
		t.Fatalf("reports = %v, want not configured", progress.reports)
	}
}
