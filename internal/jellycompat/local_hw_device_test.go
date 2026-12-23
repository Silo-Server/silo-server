package jellycompat

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// A Jellyfin client's transcode on the API host must run on the configured
// playback.hw_device, the same device the native path and jellycompat's own
// tone-map probe use, not on whichever render node sorts first.
func TestLocalCompatTranscodeUsesConfiguredHWDevice(t *testing.T) {
	const device = "/dev/dri/renderD199"
	// The fake ffmpeg never writes a manifest; don't wait the full startup budget.
	previousTimeout := compatManifestStartupTimeout
	compatManifestStartupTimeout = 100 * time.Millisecond
	t.Cleanup(func() { compatManifestStartupTimeout = previousTimeout })
	version := testCompatVersion()
	version.AudioTracks[0].Channels = 2
	source := testCompatSource(NewResourceIDCodec(), version)
	inputPath := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(inputPath, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	store := NewPlaybackSessionStore(time.Hour, nil)
	store.Put(PlaybackSession{
		ID: "play-1", CompatToken: "token-1", UpstreamSessionID: "upstream-1", UpstreamPlayMethod: "transcode",
		MediaSources: []PlaybackMediaSource{source},
	})
	manager := &testCompatSessionManager{sessions: map[string]*playback.Session{
		"upstream-1": {ID: "upstream-1", UserID: 7, ProfileID: "profile-1", MediaFileID: version.FileID, PlayMethod: playback.PlayTranscode, BasePlayMethod: playback.PlayTranscode},
	}}
	cfg := &config.Config{}
	cfg.Playback.TranscodeEnabled = true
	cfg.Playback.HWAccel = "vaapi"
	cfg.Playback.HWDevice = device
	cfg.Playback.TranscodeDir = t.TempDir()
	cfg.Playback.FFmpegPath = writeCompatTestFFmpeg(t)
	handler := NewPlaybackHandler(cfg, nil, nil, nil, store, manager,
		testCompatFileResolver{file: &models.MediaFile{ID: version.FileID, FilePath: inputPath}}, nil)

	if got := handler.tm.Config().HWDevice; got != device {
		t.Fatalf("reconstruction runtime HWDevice = %q, want %q", got, device)
	}
	transcodeSession, err := handler.ensureTranscodeSession(t.Context(), "play-1", "upstream-1", source)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = transcodeSession.Close() })
	if got := transcodeSession.Opts().HWDevice; got != device {
		t.Fatalf("local transcode HWDevice = %q, want %q", got, device)
	}
}
