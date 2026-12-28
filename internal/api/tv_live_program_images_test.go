package api

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/secret"
)

// Program images need the server's cipher, to read the addresses the
// publisher sealed: without it they are off, and the log says why once.
func TestProgramImagesWithoutTheCipherSayTheyAreOff(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	// Never connected: a pool connects on first use.
	pool, err := pgxpool.New(t.Context(), "postgres://nobody@127.0.0.1:1/none")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	cfg := &config.Config{}
	cfg.Auth.JWTSecret = "secret"
	core := &liveTV{}
	if err := buildLiveTVProgramImages(Dependencies{DB: pool, Config: cfg}, core); err != nil {
		t.Fatal(err)
	}
	if core.programImages != nil {
		t.Fatal("program images were built without the cipher")
	}
	if !strings.Contains(logs.String(), "TV program images are off") {
		t.Errorf("no line says program images are off: %q", logs.String())
	}
}

func TestLiveTVImageDirs(t *testing.T) {
	tempRoot := t.TempDir()
	t.Setenv("TMPDIR", tempRoot)
	t.Setenv(ChannelLogoDirEnv, "")
	t.Setenv(ProgramImageDirEnv, "")

	wantFallback := filepath.Join(tempRoot, "tv-channel-logos")

	cases := []struct {
		name         string
		envVal       string
		transcodeDir string
		wantDir      string
		wantFallback string
	}{
		{
			name:         "top-level mount gets temp fallback outside transcode dir",
			transcodeDir: "/transcode-ram",
			wantDir:      "/tv-channel-logos",
			wantFallback: wantFallback,
		},
		{
			name:         "trailing slash on top-level mount is cleaned",
			transcodeDir: "/transcode-ram/",
			wantDir:      "/tv-channel-logos",
			wantFallback: wantFallback,
		},
		{
			name:         "explicit env path disables fallback",
			envVal:       "/custom/logos/",
			transcodeDir: "/transcode-ram",
			wantDir:      "/custom/logos",
			wantFallback: "",
		},
		{
			name:         "sibling already in temp dir skips duplicate fallback",
			transcodeDir: filepath.Join(tempRoot, "silo-transcode"),
			wantDir:      wantFallback,
			wantFallback: "",
		},
		{
			name:         "transcode dir equal to temp dir does not nest fallback inside transcode dir",
			transcodeDir: tempRoot,
			wantDir:      filepath.Join(filepath.Dir(tempRoot), "tv-channel-logos"),
			wantFallback: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(ChannelLogoDirEnv, tc.envVal)
			gotDir, gotFallback := liveTVImageDirs(ChannelLogoDirEnv, "tv-channel-logos", tc.transcodeDir)
			if gotDir != tc.wantDir || gotFallback != tc.wantFallback {
				t.Errorf("liveTVImageDirs(%q) = (%q, %q), want (%q, %q)",
					tc.transcodeDir, gotDir, gotFallback, tc.wantDir, tc.wantFallback)
			}
		})
	}
}

// When the transcode directory's parent cannot be written (as with a top-level
// mount such as /transcode-ram), both logo and program image caches fall back
// to os.TempDir outside the transcode directory while preserving working
// sibling caches and explicit env paths.
func TestLiveTVImagesFallBackWhenTranscodeParentIsUnwritable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory mode permissions")
	}

	newDeps := func(t *testing.T, transcodeDir string) Dependencies {
		t.Helper()
		pool, err := pgxpool.New(t.Context(), "postgres://nobody@127.0.0.1:1/none")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		cipher, err := secret.New(bytes.Repeat([]byte{1}, secret.MinMasterKeyLen))
		if err != nil {
			t.Fatal(err)
		}
		cfg := &config.Config{}
		cfg.Auth.JWTSecret = "secret"
		cfg.Playback.TranscodeDir = transcodeDir
		return Dependencies{DB: pool, SecretCipher: cipher, Config: cfg}
	}

	t.Run("unwritable parent falls back outside transcode dir", func(t *testing.T) {
		parent := filepath.Join(t.TempDir(), "ro-parent")
		transcodeDir := filepath.Join(parent, "transcode-ram")
		if err := os.MkdirAll(transcodeDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(parent, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })

		fallbackRoot := t.TempDir()
		t.Setenv("TMPDIR", fallbackRoot)
		t.Setenv(ChannelLogoDirEnv, "")
		t.Setenv(ProgramImageDirEnv, "")

		core := &liveTV{}
		deps := newDeps(t, transcodeDir)
		if err := buildLiveTVLogos(deps, core); err != nil {
			t.Fatal(err)
		}
		if err := buildLiveTVProgramImages(deps, core); err != nil {
			t.Fatal(err)
		}
		if err := startLiveTVLogos(t.Context(), core); err != nil {
			t.Fatal(err)
		}
		if err := startLiveTVProgramImages(t.Context(), core); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = closeLiveTVLogos(context.Background(), core)
			_ = closeLiveTVProgramImages(context.Background(), core)
		})

		if core.logos == nil || core.programImages == nil {
			t.Fatalf("expected both caches to start on fallback, got logos=%v programImages=%v", core.logos != nil, core.programImages != nil)
		}
		for _, name := range []string{"tv-channel-logos", "tv-program-images"} {
			if _, err := os.Stat(filepath.Join(fallbackRoot, name)); err != nil {
				t.Errorf("fallback cache %q was not created: %v", name, err)
			}
			if _, err := os.Stat(filepath.Join(transcodeDir, name)); !os.IsNotExist(err) {
				t.Errorf("cache %q must not live inside transcode dir", name)
			}
		}
		// Orphaned transcode cleanup on transcodeDir must not affect either cache.
		if _, err := playback.CleanupOrphanedTranscodeDirs(transcodeDir, nil, 0); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"tv-channel-logos", "tv-program-images"} {
			if _, err := os.Stat(filepath.Join(fallbackRoot, name)); err != nil {
				t.Errorf("fallback cache %q disappeared after transcode cleanup: %v", name, err)
			}
		}
	})

	t.Run("writable parent preserves sibling cache without creating fallback", func(t *testing.T) {
		parent := t.TempDir()
		transcodeDir := filepath.Join(parent, "transcode")
		if err := os.MkdirAll(transcodeDir, 0o700); err != nil {
			t.Fatal(err)
		}
		fallbackRoot := t.TempDir()
		t.Setenv("TMPDIR", fallbackRoot)
		t.Setenv(ChannelLogoDirEnv, "")
		t.Setenv(ProgramImageDirEnv, "")

		core := &liveTV{}
		deps := newDeps(t, transcodeDir)
		if err := buildLiveTVLogos(deps, core); err != nil {
			t.Fatal(err)
		}
		if err := startLiveTVLogos(t.Context(), core); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = closeLiveTVLogos(context.Background(), core) })

		if core.logos == nil {
			t.Fatal("logos did not start with writable parent")
		}
		if _, err := os.Stat(filepath.Join(parent, "tv-channel-logos")); err != nil {
			t.Errorf("sibling cache was not used: %v", err)
		}
		if _, err := os.Stat(filepath.Join(fallbackRoot, "tv-channel-logos")); !os.IsNotExist(err) {
			t.Errorf("fallback cache should not be created when sibling works")
		}
	})

	t.Run("explicit env dir does not fall back when unwritable", func(t *testing.T) {
		parent := filepath.Join(t.TempDir(), "ro-explicit")
		if err := os.MkdirAll(parent, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })

		fallbackRoot := t.TempDir()
		t.Setenv("TMPDIR", fallbackRoot)
		t.Setenv(ChannelLogoDirEnv, filepath.Join(parent, "logos"))

		core := &liveTV{}
		deps := newDeps(t, "/transcode-ram")
		if err := buildLiveTVLogos(deps, core); err != nil {
			t.Fatal(err)
		}
		if err := startLiveTVLogos(t.Context(), core); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = closeLiveTVLogos(context.Background(), core) })

		if core.logos != nil {
			t.Fatal("explicit unwritable cache dir should not fall back")
		}
		if _, err := os.Stat(filepath.Join(fallbackRoot, "tv-channel-logos")); !os.IsNotExist(err) {
			t.Errorf("fallback cache should not be created when explicit env dir is set")
		}
	})
}
