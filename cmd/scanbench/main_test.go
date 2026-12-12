package main

import (
	"encoding/json/v2"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/scanbench"
)

func TestMatchWritesOnlyJSONToStdout(t *testing.T) {
	dir := t.TempDir()
	stdout, err := os.CreateTemp(dir, "stdout")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdout.Close() }()
	stderr, err := os.CreateTemp(dir, "stderr")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stderr.Close() }()
	savedStdout, savedStderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = stdout, stderr
	defer func() { os.Stdout, os.Stderr = savedStdout, savedStderr }()

	if err := runMatch([]string{"-iters", "1", "-out", "-"}); err != nil {
		t.Fatal(err)
	}
	if _, err := stdout.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	var report scanbench.Report
	if err := json.UnmarshalRead(stdout, &report); err != nil {
		t.Fatalf("decode stdout report: %v", err)
	}
	if report.Kind != scanbench.ReportKindMatch || report.Match == nil {
		t.Fatalf("expected match report, got %+v", report)
	}
	if _, err := stderr.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	output, err := io.ReadAll(stderr)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(output), "Match Corpus:") {
		t.Fatalf("summary absent from stderr: %s", output)
	}
}
