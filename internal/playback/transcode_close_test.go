package playback

import (
	"context"
	"errors"
	"testing"
)

// newRunningFakeSession returns a session running a stand-in FFmpeg that
// lives until killed. The binary sits outside the output directory, which
// Close removes.
func newRunningFakeSession(t *testing.T) *TranscodeSession {
	t.Helper()
	dir := t.TempDir()
	s := &TranscodeSession{
		outputDir: dir,
		opts: TranscodeOpts{
			SessionID:  "sess-close",
			FFmpegPath: fakeFFmpegScript(t),
			OutputDir:  dir,
		},
	}
	t.Cleanup(func() {
		s.StopThrottler()
		_ = s.Close()
	})
	if err := s.Restart(context.Background(), 0, 0); err != nil {
		t.Fatal(err)
	}
	return s
}

// sessionClosers are the two ways a session ends; both are terminal.
var sessionClosers = []struct {
	name  string
	close func(*TranscodeSession) error
}{
	{"Close", (*TranscodeSession).Close},
	{"CloseProcess", (*TranscodeSession).CloseProcess},
}

// requireClosed fails unless s has no live generation: its current done is
// closed and it reports nothing running.
func requireClosed(t *testing.T, s *TranscodeSession, restartErr error) {
	t.Helper()
	select {
	case <-s.Done():
	default:
		t.Fatalf("the session was closed with a generation alive (restart: %v)", restartErr)
	}
	if s.IsRunning() {
		t.Fatalf("a closed session runs (restart: %v)", restartErr)
	}
}

// A restart that begins after the session closed is refused: it starts no
// FFmpeg and runs no restart hook.
func TestRestartAfterCloseIsRefused(t *testing.T) {
	for _, closer := range sessionClosers {
		t.Run(closer.name, func(t *testing.T) {
			s := newRunningFakeSession(t)
			hooked := false
			s.SetRestartHook(func(context.Context) { hooked = true })
			if err := closer.close(s); err != nil {
				t.Fatal(err)
			}

			err := s.Restart(context.Background(), 10, 5)
			if !errors.Is(err, ErrSessionSuperseded) {
				t.Fatalf("restart after %s = %v, want ErrSessionSuperseded", closer.name, err)
			}
			requireClosed(t, s, err)
			if hooked {
				t.Fatal("a refused restart ran the restart hook")
			}
		})
	}
}
