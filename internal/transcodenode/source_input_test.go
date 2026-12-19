package transcodenode

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/chapterthumbs"
	"github.com/Silo-Server/silo-server/internal/nodesource"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

// The core keeps a file's chapter frames off a node for an hour after the
// node answers 409 for it, so only a mount that does not show the file may
// answer 409. A mount that is not answering, hung or waiting on a macOS
// prompt, answers 503. Both carry the reason the core extracts locally on.
func TestChapterExtractionAnswersAMountThatIsNotAnsweringWith503(t *testing.T) {
	server := newTestServer(t)
	handler := server.Handler()
	const grant = "/media/movie.mkv"
	body, err := json.Marshal(chapterthumbs.RemoteExtractRequest{SourceGrant: grant})
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		refusal error
		status  int
	}{
		"mount mismatch":      {refusal: &nodesource.MountMismatchError{Path: grant, NodeErr: os.ErrNotExist}, status: http.StatusConflict},
		"mount not answering": {refusal: fmt.Errorf("%w: %q: no answer", nodesource.ErrMountUnresponsive, grant), status: http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			sourcesOf(server).refuse(grant, tc.refusal)
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, signed(t, httptest.NewRequest(http.MethodPost, "/chapter-thumbnails/extract", bytes.NewReader(body))))
			if rr.Code != tc.status {
				t.Fatalf("status %d (%s), want %d", rr.Code, rr.Body, tc.status)
			}
			assertChapterFallsBackToLocal(t, rr.Body.Bytes())
		})
	}
}

// datedSource is an open source the core granted at one modification time
// and this node's mount shows at another.
type datedSource struct {
	nodesource.Source
	size           int64
	granted, input time.Time
}

func (s datedSource) Size() int64             { return s.size }
func (s datedSource) ModTime() time.Time      { return s.granted }
func (s datedSource) InputModTime() time.Time { return s.input }

// A tone-mapped job carries the catalog's file revision, and playback rechecks
// its modification time against the node's file. On a node whose mount dates
// the file differently, the granted revision must pass that check.
func TestToneMapRevisionOnNodePassesTheNodeFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(path, []byte("movie"), 0o600); err != nil {
		t.Fatal(err)
	}
	input := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(path, input, input); err != nil {
		t.Fatal(err)
	}
	granted := time.Unix(1_700_000_000, 123_456_000)
	source := datedSource{size: 5, granted: granted, input: input}
	catalog := tonemap.SourceRevision{MediaFileID: 7, FileSize: 5, FileModifiedUnixNano: granted.UnixNano()}

	if err := catalog.ValidatePath(t.Context(), path); !errors.Is(err, tonemap.ErrSourceRevisionChanged) {
		t.Fatalf("the catalog's revision against the node's file = %v, want it refused", err)
	}
	if err := toneMapRevisionOnNode(catalog, source).ValidatePath(t.Context(), path); err != nil {
		t.Fatalf("the granted revision on the node = %v, want it accepted", err)
	}

	// A revision the core did not grant is refused, even when its time is the
	// one this node's mount gives the granted file.
	stale := catalog
	stale.FileModifiedUnixNano = input.UnixNano()
	if err := toneMapRevisionOnNode(stale, source).ValidatePath(t.Context(), path); !errors.Is(err, tonemap.ErrSourceRevisionChanged) {
		t.Fatalf("a revision the core did not grant = %v, want it refused", err)
	}
}

// A start the node's mount refuses names that cause, so the core skips the
// node on a software retry instead of guessing from its own records.
func TestStartNamesItsMountRefusal(t *testing.T) {
	const grant = "/media/movie.mkv"
	for name, tc := range map[string]struct {
		refusal error
		status  int
		code    string
	}{
		"mount mismatch":      {refusal: &nodesource.MountMismatchError{Path: grant, NodeErr: os.ErrNotExist}, status: http.StatusConflict, code: "mount_mismatch"},
		"mount not answering": {refusal: fmt.Errorf("open: %w", nodesource.ErrMountUnresponsive), status: http.StatusServiceUnavailable, code: "mount_unresponsive"},
	} {
		t.Run(name, func(t *testing.T) {
			server := newTestServer(t)
			sourcesOf(server).refuse(grant, tc.refusal)
			rr := postStartRequest(t, server, TranscodeStartRequest{
				SessionID: "refused-mount", InputPath: grant,
				TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2,
			})
			if rr.Code != tc.status || rr.Header().Get("X-Silo-Source-Error") != tc.code {
				t.Fatalf("refused mount returned %d, headers %v; want %d with %q", rr.Code, rr.Header(), tc.status, tc.code)
			}
		})
	}
}
