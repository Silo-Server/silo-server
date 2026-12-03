package transcodenode

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/Silo-Server/silo-server/internal/nodesessions"
	"github.com/Silo-Server/silo-server/internal/nodesource"
)

// TestOpenAudiobookSourceRetriesTooManyRequests guards B-A7#2/T60: opening a
// multi-file audiobook survives transient HTTP 429 responses from the core by
// retrying with Retry-After instead of failing the whole start.
func TestOpenAudiobookSourceRetriesTooManyRequests(t *testing.T) {
	part := filepath.Join(t.TempDir(), "part1.m4b")
	if err := os.WriteFile(part, []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(part)
	if err != nil {
		t.Fatal(err)
	}
	var attempts atomic.Int32
	opener := nodesource.NewOpener(func(_ context.Context, grant string) (*nodesource.OpenResponse, error) {
		if attempts.Add(1) <= 2 {
			return nil, &nodesource.StatusError{Op: "open", Status: http.StatusTooManyRequests}
		}
		return &nodesource.OpenResponse{
			Grant:           grant,
			Path:            part,
			Size:            info.Size(),
			ModTimeUnixNano: info.ModTime().UnixNano(),
			ETag:            "etag-part1",
		}, nil
	}, slog.New(slog.DiscardHandler))
	t.Cleanup(func() { _ = opener.Close() })

	srv := NewServer(nil, nodesessions.NewLocalTracker())
	srv.SetSourceOpener(opener)

	src, err := srv.openAudiobookSource(t.Context(), []string{"grant-1"})
	if err != nil {
		t.Fatalf("openAudiobookSource failed after transient 429s: %v", err)
	}
	defer func() { _ = src.Close() }()
	if got := attempts.Load(); got != 3 {
		t.Fatalf("attempts = %d, want 3", got)
	}
}
