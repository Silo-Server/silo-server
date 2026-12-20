package corebackend

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodecontrol"
)

type fakeArtifactCore struct {
	mu      sync.Mutex
	reports []string
	err     error
}

func (f *fakeArtifactCore) ReportArtifactMissing(_ context.Context, token string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reports = append(f.reports, token)
	return f.err
}

// TestMissingAndUnattestedArtifactsRequeueOnce: the 404 of a download and the
// failed attestation of its retry report the same token, which the core
// hears once; another token is reported on its own.
func TestMissingAndUnattestedArtifactsRequeueOnce(t *testing.T) {
	core := &fakeArtifactCore{}
	artifacts := NewArtifacts(core)
	now := time.Now()
	artifacts.now = func() time.Time { return now }
	for _, token := range []string{"token-a", "token-a", "token-b"} {
		if err := artifacts.Report(t.Context(), token); err != nil {
			t.Fatal(err)
		}
	}
	if len(core.reports) != 2 || core.reports[0] != "token-a" || core.reports[1] != "token-b" {
		t.Fatalf("reports = %v; want each token once", core.reports)
	}
	now = now.Add(artifactMissQuiet)
	if err := artifacts.Report(t.Context(), "token-a"); err != nil || len(core.reports) != 3 {
		t.Fatalf("report after the quiet period = %v, %v", err, core.reports)
	}
}

// TestArtifactMissRefusalIsFinalAndFailuresRetry: a token the core refuses is
// not reported again or logged; a report lost in transit is sent again.
func TestArtifactMissRefusalIsFinalAndFailuresRetry(t *testing.T) {
	core := &fakeArtifactCore{err: &nodecontrol.StatusError{Status: http.StatusForbidden, Reason: nodecontrol.ProxyRefusalWrongProxy}}
	artifacts := NewArtifacts(core)
	for range 2 {
		if err := artifacts.Report(t.Context(), "foreign-token"); err != nil {
			t.Fatalf("refused report = %v; want nil", err)
		}
	}
	if len(core.reports) != 1 {
		t.Fatalf("refused token reported %d times", len(core.reports))
	}
	core.err = errors.New("connection refused")
	for range 2 {
		if err := artifacts.Report(t.Context(), "lost-token"); err == nil {
			t.Fatal("a failed report returned nil")
		}
	}
	if len(core.reports) != 3 {
		t.Fatalf("failed report was not sent again: %v", core.reports)
	}
}
