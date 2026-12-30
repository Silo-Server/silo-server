package playback

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type stalledResponseWriter struct {
	header          http.Header
	writeStarted    chan struct{}
	deadlineExpired chan struct{}
	startOnce       sync.Once
	expireOnce      sync.Once
}

func newStalledResponseWriter() *stalledResponseWriter {
	return &stalledResponseWriter{
		header:          make(http.Header),
		writeStarted:    make(chan struct{}),
		deadlineExpired: make(chan struct{}),
	}
}

func (w *stalledResponseWriter) Header() http.Header { return w.header }
func (*stalledResponseWriter) WriteHeader(int)       {}

func (w *stalledResponseWriter) Write([]byte) (int, error) {
	w.startOnce.Do(func() { close(w.writeStarted) })
	<-w.deadlineExpired
	return 0, os.ErrDeadlineExceeded
}

func (w *stalledResponseWriter) SetWriteDeadline(deadline time.Time) error {
	if !deadline.After(time.Now()) {
		w.expireOnce.Do(func() { close(w.deadlineExpired) })
	}
	return nil
}

// streamingFakeFFmpegScript stands in for a remux: it writes to stdout forever
// and only ever stops when it is killed. Capability probes (`-bsfs`) answer
// immediately instead, so the serve path is not blocked before it starts.
func streamingFakeFFmpegScript(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ffmpeg")
	script := "#!/bin/sh\n" +
		"for arg in \"$@\"; do\n" +
		"  if [ \"$arg\" = \"pipe:1\" ]; then\n" +
		"    while :; do printf '0123456789'; sleep 0.01; done\n" +
		"  fi\n" +
		"done\n" +
		"exit 0\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestServeRemuxAbortInterruptsBlockedClientWrite(t *testing.T) {
	source := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(source, []byte("not really a movie"), 0o644); err != nil {
		t.Fatal(err)
	}

	abort := make(chan struct{})
	writer := newStalledResponseWriter()
	request := httptest.NewRequest(http.MethodGet, "/api/v1/stream/session-1", nil)
	ffmpegPath := streamingFakeFFmpegScript(t)
	served := make(chan error, 1)
	go func() {
		served <- ServeRemuxWithOptions(writer, request, source, "mp4", 0, false, 0, 0, RemuxServeOptions{
			FFmpegPath: ffmpegPath,
			Abort:      abort,
		})
	}()

	select {
	case <-writer.writeStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("remux never reached the blocked client write")
	}
	close(abort)
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("ServeRemuxWithOptions after abort = %v, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("remux outlived an abort while its client write was blocked")
	}
}

// Two transports can share a session — a client that reconnects while the old
// response is still draining — and a stop has to end both.
func TestWatchTransportStopSignalsEveryTransport(t *testing.T) {
	sessions := NewSessionManager(0, 0)
	session := startPlaybackTestSession(t, sessions, 1, "profile-1", 100, PlayRemux)

	first, releaseFirst := sessions.WatchTransportStop(session.ID)
	defer releaseFirst()
	second, releaseSecond := sessions.WatchTransportStop(session.ID)
	defer releaseSecond()

	if err := sessions.StopSession(session.ID); err != nil {
		t.Fatalf("StopSession: %v", err)
	}
	for i, stop := range []<-chan struct{}{first, second} {
		select {
		case <-stop:
		case <-time.After(time.Second):
			t.Fatalf("transport %d was left streaming after its session was stopped", i)
		}
	}
}

// The serving handler calls BeginTransport and WatchTransportStop as two
// separate steps. A stop landing between them used to register a watcher under
// an id nothing would ever signal again, and the progressive remux it guarded
// ran to EOF serving a route the server had already withdrawn. A watch for a
// session that is already gone reports the stop it missed.
func TestWatchTransportStopAfterStopSessionIsAlreadyClosed(t *testing.T) {
	sessions := NewSessionManager(0, 0)
	session := startPlaybackTestSession(t, sessions, 1, "profile-1", 100, PlayRemux)
	if err := sessions.BeginTransport(session.ID); err != nil {
		t.Fatalf("BeginTransport: %v", err)
	}
	if err := sessions.StopSession(session.ID); err != nil {
		t.Fatalf("StopSession: %v", err)
	}

	stop, release := sessions.WatchTransportStop(session.ID)
	select {
	case <-stop:
	default:
		t.Fatal("a transport registered after its session was stopped was left waiting for a signal that can never come")
	}

	// The release is a no-op for a watcher that was never registered, and must
	// stay safe to call from the serving handler's defer.
	release()
	release()
	sessions.mu.RLock()
	remaining := len(sessions.transportStops)
	sessions.mu.RUnlock()
	if remaining != 0 {
		t.Fatalf("transportStops holds %d sessions, want 0", remaining)
	}
}
