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
	"github.com/Silo-Server/silo-server/internal/livetv/channellogo"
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

	resolve := func(dirEnv, name, transcodeDir string) (string, string) {
		dir, fallbackFn := liveTVImageConfig(dirEnv, name, transcodeDir)
		if fallbackFn == nil {
			return dir, ""
		}
		return dir, fallbackFn()
	}

	for _, cache := range []struct {
		env  string
		name string
	}{
		{ChannelLogoDirEnv, "tv-channel-logos"},
		{ProgramImageDirEnv, "tv-program-images"},
	} {
		t.Run(cache.name, func(t *testing.T) {
			wantFallback := filepath.Join(tempRoot, cache.name)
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
					wantDir:      "/" + cache.name,
					wantFallback: wantFallback,
				},
				{
					name:         "trailing slash on top-level mount is cleaned",
					transcodeDir: "/transcode-ram/",
					wantDir:      "/" + cache.name,
					wantFallback: wantFallback,
				},
				{
					name:         "explicit env path disables fallback",
					envVal:       "/custom/cache/",
					transcodeDir: "/transcode-ram",
					wantDir:      "/custom/cache",
					wantFallback: "",
				},
				{
					name:         "explicit env path preserves trailing spaces verbatim",
					envVal:       "/custom/cache ",
					transcodeDir: "/transcode-ram",
					wantDir:      "/custom/cache ",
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
					wantDir:      filepath.Join(filepath.Dir(tempRoot), cache.name),
					wantFallback: "",
				},
				{
					name:         "transcode dir inside fallback cache dir rejects fallback",
					transcodeDir: filepath.Join(wantFallback, "transcode"),
					wantDir:      filepath.Join(wantFallback, cache.name),
					wantFallback: "",
				},
			}

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					t.Setenv(cache.env, tc.envVal)
					gotDir, gotFallback := resolve(cache.env, cache.name, tc.transcodeDir)
					if gotDir != tc.wantDir || gotFallback != tc.wantFallback {
						t.Errorf("liveTVImageConfig(%q, %q, %q) = (%q, %q), want (%q, %q)",
							cache.env, cache.name, tc.transcodeDir, gotDir, gotFallback, tc.wantDir, tc.wantFallback)
					}
				})
			}
		})
	}

	t.Run("relative transcode dir and absolute TMPDIR pointing to it suppresses fallback", func(t *testing.T) {
		base := t.TempDir()
		absTranscode := filepath.Join(base, "transcode-ram")
		if err := os.MkdirAll(absTranscode, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Chdir(base)
		for _, cache := range []struct{ env, name string }{
			{ChannelLogoDirEnv, "tv-channel-logos"},
			{ProgramImageDirEnv, "tv-program-images"},
		} {
			t.Setenv(cache.env, "")
			t.Setenv("TMPDIR", absTranscode)
			_, gotFallback := resolve(cache.env, cache.name, "transcode-ram")
			if gotFallback != "" {
				t.Errorf("%s: relative transcode dir with matching absolute TMPDIR got fallback %q, want empty", cache.name, gotFallback)
			}
			// Absent leaf transcode dir with absolute TMPDIR pointing to the same absent path.
			absAbsent := filepath.Join(base, "absent-transcode")
			t.Setenv("TMPDIR", absAbsent)
			_, gotAbsent := resolve(cache.env, cache.name, filepath.Join(".", "absent-transcode"))
			if gotAbsent != "" {
				t.Errorf("%s: absent relative transcode dir with matching absolute TMPDIR got fallback %q, want empty", cache.name, gotAbsent)
			}
		}
	})

	t.Run("symlink aliases suppress fallback inside transcode dir including absent leaves", func(t *testing.T) {
		base := t.TempDir()
		realTranscode := filepath.Join(base, "real-transcode")
		if err := os.MkdirAll(realTranscode, 0o700); err != nil {
			t.Fatal(err)
		}
		linkTranscode := filepath.Join(base, "link-transcode")
		if err := os.Symlink(realTranscode, linkTranscode); err != nil {
			t.Fatal(err)
		}
		linkTmp := filepath.Join(base, "link-tmp")
		if err := os.Symlink(realTranscode, linkTmp); err != nil {
			t.Fatal(err)
		}
		// Symlinked parent directory with an absent transcode leaf under it.
		realParent := filepath.Join(base, "real-parent")
		if err := os.MkdirAll(realParent, 0o700); err != nil {
			t.Fatal(err)
		}
		linkParent := filepath.Join(base, "link-parent")
		if err := os.Symlink(realParent, linkParent); err != nil {
			t.Fatal(err)
		}

		aliasCases := []struct {
			name         string
			transcodeDir string
			tmpDir       string
		}{
			{
				name:         "transcode symlink to TMPDIR",
				transcodeDir: linkTranscode,
				tmpDir:       realTranscode,
			},
			{
				name:         "TMPDIR symlink to transcode dir",
				transcodeDir: realTranscode,
				tmpDir:       linkTmp,
			},
			{
				name:         "absent leaf under symlinked parent",
				transcodeDir: filepath.Join(linkParent, "transcode-ram"),
				tmpDir:       filepath.Join(realParent, "transcode-ram"),
			},
		}

		for _, tc := range aliasCases {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("TMPDIR", tc.tmpDir)
				for _, cache := range []struct{ env, name string }{
					{ChannelLogoDirEnv, "tv-channel-logos"},
					{ProgramImageDirEnv, "tv-program-images"},
				} {
					t.Setenv(cache.env, "")
					_, gotFallback := resolve(cache.env, cache.name, tc.transcodeDir)
					if gotFallback != "" {
						t.Errorf("%s: symlink alias (%q vs %q) got fallback %q, want empty",
							cache.name, tc.transcodeDir, tc.tmpDir, gotFallback)
					}
				}
			})
		}
	})

	t.Run("dangling symlink components reject fallback", func(t *testing.T) {
		base := t.TempDir()
		missingTarget := filepath.Join(base, "missing-tmp")
		danglingTranscode := filepath.Join(base, "dangling-transcode")
		if err := os.Symlink(missingTarget, danglingTranscode); err != nil {
			t.Fatal(err)
		}
		danglingParent := filepath.Join(base, "dangling-parent")
		if err := os.Symlink(filepath.Join(base, "missing-parent"), danglingParent); err != nil {
			t.Fatal(err)
		}
		danglingTmp := filepath.Join(base, "dangling-tmp")
		if err := os.Symlink(filepath.Join(base, "missing-other"), danglingTmp); err != nil {
			t.Fatal(err)
		}

		danglingCases := []struct {
			name         string
			transcodeDir string
			tmpDir       string
		}{
			{
				name:         "dangling transcode symlink targeting missing TMPDIR",
				transcodeDir: danglingTranscode,
				tmpDir:       missingTarget,
			},
			{
				name:         "dangling intermediate component in transcode dir",
				transcodeDir: filepath.Join(danglingParent, "transcode-ram"),
				tmpDir:       tempRoot,
			},
			{
				name:         "dangling TMPDIR symlink",
				transcodeDir: "/transcode-ram",
				tmpDir:       danglingTmp,
			},
		}

		for _, tc := range danglingCases {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("TMPDIR", tc.tmpDir)
				for _, cache := range []struct{ env, name string }{
					{ChannelLogoDirEnv, "tv-channel-logos"},
					{ProgramImageDirEnv, "tv-program-images"},
				} {
					t.Setenv(cache.env, "")
					_, gotFallback := resolve(cache.env, cache.name, tc.transcodeDir)
					if gotFallback != "" {
						t.Errorf("%s: dangling symlink (%q vs %q) got fallback %q, want empty",
							cache.name, tc.transcodeDir, tc.tmpDir, gotFallback)
					}
				}
			})
		}
	})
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

	t.Run("writable parent preserves sibling caches without creating fallback", func(t *testing.T) {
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
			t.Fatalf("expected both caches to start with writable parent, got logos=%v programImages=%v", core.logos != nil, core.programImages != nil)
		}
		for _, name := range []string{"tv-channel-logos", "tv-program-images"} {
			if _, err := os.Stat(filepath.Join(parent, name)); err != nil {
				t.Errorf("sibling cache %q was not used: %v", name, err)
			}
			if _, err := os.Stat(filepath.Join(fallbackRoot, name)); !os.IsNotExist(err) {
				t.Errorf("fallback cache %q should not be created when sibling works", name)
			}
		}
	})

	t.Run("explicit env dirs preserve trailing spaces and do not fall back when unwritable", func(t *testing.T) {
		writableBase := t.TempDir()
		logoTrailing := filepath.Join(writableBase, "logos ")
		progTrailing := filepath.Join(writableBase, "programs ")
		fallbackRoot := t.TempDir()
		t.Setenv("TMPDIR", fallbackRoot)
		t.Setenv(ChannelLogoDirEnv, logoTrailing)
		t.Setenv(ProgramImageDirEnv, progTrailing)

		core := &liveTV{}
		deps := newDeps(t, "/transcode-ram")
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
			t.Fatalf("expected both explicit trailing-space dirs to start, got logos=%v programImages=%v", core.logos != nil, core.programImages != nil)
		}
		if _, err := os.Stat(logoTrailing); err != nil {
			t.Errorf("explicit trailing-space logo dir was not created verbatim: %v", err)
		}
		if _, err := os.Stat(progTrailing); err != nil {
			t.Errorf("explicit trailing-space program dir was not created verbatim: %v", err)
		}
		if _, err := os.Stat(strings.TrimSpace(logoTrailing)); !os.IsNotExist(err) {
			t.Errorf("trimmed logo dir should not be created")
		}
		if _, err := os.Stat(strings.TrimSpace(progTrailing)); !os.IsNotExist(err) {
			t.Errorf("trimmed program dir should not be created")
		}

		roParent := filepath.Join(t.TempDir(), "ro-explicit")
		if err := os.MkdirAll(roParent, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(roParent, 0o700) })

		t.Setenv(ChannelLogoDirEnv, filepath.Join(roParent, "logos "))
		t.Setenv(ProgramImageDirEnv, filepath.Join(roParent, "programs "))
		coreRO := &liveTV{}
		if err := buildLiveTVLogos(deps, coreRO); err != nil {
			t.Fatal(err)
		}
		if err := buildLiveTVProgramImages(deps, coreRO); err != nil {
			t.Fatal(err)
		}
		if err := startLiveTVLogos(t.Context(), coreRO); err != nil {
			t.Fatal(err)
		}
		if err := startLiveTVProgramImages(t.Context(), coreRO); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = closeLiveTVLogos(context.Background(), coreRO)
			_ = closeLiveTVProgramImages(context.Background(), coreRO)
		})

		if coreRO.logos != nil || coreRO.programImages != nil {
			t.Fatalf("explicit unwritable cache dirs should not fall back, got logos=%v programImages=%v", coreRO.logos != nil, coreRO.programImages != nil)
		}
		for _, name := range []string{"tv-channel-logos", "tv-program-images"} {
			if _, err := os.Stat(filepath.Join(fallbackRoot, name)); !os.IsNotExist(err) {
				t.Errorf("fallback cache %q should not be created when explicit env dir is set", name)
			}
		}
	})

	t.Run("relative transcode dir with TMPDIR aliasing it never creates caches inside transcode dir", func(t *testing.T) {
		parent := filepath.Join(t.TempDir(), "ro-rel-parent")
		transcodeDir := filepath.Join(parent, "transcode-ram")
		if err := os.MkdirAll(transcodeDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(parent, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })

		t.Chdir(parent)
		t.Setenv("TMPDIR", transcodeDir)
		t.Setenv(ChannelLogoDirEnv, "")
		t.Setenv(ProgramImageDirEnv, "")

		core := &liveTV{}
		deps := newDeps(t, "transcode-ram")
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

		if core.logos != nil || core.programImages != nil {
			t.Fatalf("caches must not fall back inside transcode dir, got logos=%v programImages=%v", core.logos != nil, core.programImages != nil)
		}
		for _, name := range []string{"tv-channel-logos", "tv-program-images"} {
			if _, err := os.Stat(filepath.Join(transcodeDir, name)); !os.IsNotExist(err) {
				t.Errorf("cache %q was created inside transcode dir", name)
			}
		}
	})

	t.Run("dangling transcode symlink targeting missing TMPDIR never creates target or caches", func(t *testing.T) {
		base := t.TempDir()
		parent := filepath.Join(base, "ro-dangling-parent")
		if err := os.MkdirAll(parent, 0o700); err != nil {
			t.Fatal(err)
		}
		missingTmp := filepath.Join(base, "missing-tmp")
		transcodeLink := filepath.Join(parent, "transcode-ram")
		if err := os.Symlink(missingTmp, transcodeLink); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(parent, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })

		t.Setenv("TMPDIR", missingTmp)
		t.Setenv(ChannelLogoDirEnv, "")
		t.Setenv(ProgramImageDirEnv, "")

		core := &liveTV{}
		deps := newDeps(t, transcodeLink)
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

		if core.logos != nil || core.programImages != nil {
			t.Fatalf("dangling transcode symlink must reject fallback, got logos=%v programImages=%v", core.logos != nil, core.programImages != nil)
		}
		if _, err := os.Stat(missingTmp); !os.IsNotExist(err) {
			t.Errorf("missing TMPDIR target %q was created through fallback", missingTmp)
		}
	})

	t.Run("fallback containing transcode dir is rejected and preserves transcode segments for both caches", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			env   string
			build func(Dependencies, *liveTV) error
			start func(context.Context, *liveTV) error
			close func(context.Context, *liveTV) error
			got   func(*liveTV) bool
		}{
			{
				name:  "tv-channel-logos",
				env:   ChannelLogoDirEnv,
				build: buildLiveTVLogos,
				start: startLiveTVLogos,
				close: closeLiveTVLogos,
				got:   func(c *liveTV) bool { return c.logos != nil },
			},
			{
				name:  "tv-program-images",
				env:   ProgramImageDirEnv,
				build: buildLiveTVProgramImages,
				start: startLiveTVProgramImages,
				close: closeLiveTVProgramImages,
				got:   func(c *liveTV) bool { return c.programImages != nil },
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tmpRoot := t.TempDir()
				fallbackDir := filepath.Join(tmpRoot, tc.name)
				transcodeDir := filepath.Join(fallbackDir, "transcode")
				segmentPath := filepath.Join(transcodeDir, "session-1", "seg_000001.ts")
				if err := os.MkdirAll(filepath.Dir(segmentPath), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(segmentPath, []byte("disposable-segment"), 0o600); err != nil {
					t.Fatal(err)
				}
				// Place a regular file at the primary sibling path so opening the
				// primary cache directory fails and forces fallback evaluation.
				primaryBlocker := filepath.Join(fallbackDir, tc.name)
				if err := os.WriteFile(primaryBlocker, []byte("blocker"), 0o600); err != nil {
					t.Fatal(err)
				}

				t.Setenv("TMPDIR", tmpRoot)
				t.Setenv(ChannelLogoDirEnv, "")
				t.Setenv(ProgramImageDirEnv, "")

				core := &liveTV{}
				deps := newDeps(t, transcodeDir)
				if err := tc.build(deps, core); err != nil {
					t.Fatal(err)
				}
				if err := tc.start(t.Context(), core); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = tc.close(context.Background(), core) })

				if tc.got(core) {
					t.Fatalf("%s: fallback containing transcode dir must be rejected", tc.name)
				}
				data, err := os.ReadFile(segmentPath)
				if err != nil {
					t.Fatalf("%s: disposable transcode segment was deleted or unreadable: %v", tc.name, err)
				}
				if string(data) != "disposable-segment" {
					t.Fatalf("%s: segment content = %q, want %q", tc.name, string(data), "disposable-segment")
				}
			})
		}
	})
}

// Live TV image fallback must preserve the configured playback.transcode_dir
// path across direct, parent, and indirect symlinks traversing the fallback
// cache directory, while still allowing disjoint fallback.
func TestLiveTVImageFallbackPreservesConfiguredPlaybackPath(t *testing.T) {
	modes := []string{
		"prior",
		"resolved-in",
		"resolved-out",
		"dangling",
		"link-below-cache",
		"link-parent-below-cache",
		"external-link-via-cache",
		"disjoint",
	}
	caches := []struct {
		env  string
		name string
	}{
		{ChannelLogoDirEnv, "tv-channel-logos"},
		{ProgramImageDirEnv, "tv-program-images"},
	}

	for _, cache := range caches {
		for _, mode := range modes {
			t.Run(cache.name+"/"+mode, func(t *testing.T) {
				root := t.TempDir()
				tempDir := filepath.Join(root, "temp")
				fallback := filepath.Join(tempDir, cache.name)
				actual := filepath.Join(root, "work", "transcode")
				configured := actual

				if err := os.MkdirAll(fallback, 0o700); err != nil {
					t.Fatal(err)
				}
				switch mode {
				case "prior":
					actual = filepath.Join(fallback, "transcode")
					configured = actual
				case "resolved-in":
					actual = filepath.Join(fallback, "transcode")
					configured = filepath.Join(root, "alias")
					if err := os.Symlink(actual, configured); err != nil {
						t.Fatal(err)
					}
				case "resolved-out":
					alias := filepath.Join(root, "alias")
					if err := os.Symlink(actual, alias); err != nil {
						t.Fatal(err)
					}
					tempDir = alias
				case "dangling":
					configured = filepath.Join(root, "dangling")
					tempDir = filepath.Join(root, "missing")
					if err := os.Symlink(tempDir, configured); err != nil {
						t.Fatal(err)
					}
				case "link-below-cache":
					configured = filepath.Join(fallback, "transcode")
					if err := os.Symlink(actual, configured); err != nil {
						t.Fatal(err)
					}
				case "link-parent-below-cache", "external-link-via-cache":
					alias := filepath.Join(fallback, "alias")
					if err := os.Symlink(filepath.Dir(actual), alias); err != nil {
						t.Fatal(err)
					}
					configured = filepath.Join(alias, "transcode")
					if mode == "external-link-via-cache" {
						outer := filepath.Join(root, "outside")
						if err := os.Symlink(configured, outer); err != nil {
							t.Fatal(err)
						}
						configured = outer
					}
				}

				segment := filepath.Join("session-1", "seg_000001.ts")
				if err := os.MkdirAll(filepath.Join(actual, "session-1"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(actual, segment), []byte("seed"), 0o600); err != nil {
					t.Fatal(err)
				}
				verify := func(p string) {
					t.Helper()
					data, err := os.ReadFile(filepath.Join(p, segment))
					if err != nil || string(data) != "seed" {
						t.Errorf("segment unreachable via %s: %v", p, err)
					}
				}
				if mode != "dangling" {
					verify(configured)
				}

				t.Setenv("TMPDIR", tempDir)
				t.Setenv(cache.env, "")
				dir, fallbackFn := liveTVImageConfig(cache.env, cache.name, configured)
				if err := os.WriteFile(dir, []byte("blocked"), 0o600); err != nil {
					t.Fatal(err)
				}
				svc := channellogo.New(channellogo.Config{Dir: dir, FallbackDir: fallbackFn, Secret: "fixture"})
				err := svc.Start(t.Context())
				if err == nil {
					t.Cleanup(func() { _ = svc.Close() })
				}
				wantStart := mode == "disjoint"
				if (err == nil) != wantStart {
					t.Errorf("cache started=%v (err=%v), want started=%v", err == nil, err, wantStart)
				}
				verify(actual)
				if mode != "dangling" {
					verify(configured)
				} else if _, statErr := os.Stat(tempDir); !os.IsNotExist(statErr) {
					t.Errorf("dangling target %q was materialized", tempDir)
				}
			})
		}

		for _, dotdotMode := range []string{"symlink-dotdot-relative", "symlink-dotdot-absolute", "symlink-dotdot-disjoint"} {
			t.Run(cache.name+"/"+dotdotMode, func(t *testing.T) {
				root := t.TempDir()
				tempDir := filepath.Join(root, "temp")
				storage := filepath.Join(tempDir, cache.name)
				if dotdotMode == "symlink-dotdot-disjoint" {
					storage = filepath.Join(root, "work")
				}
				actual := filepath.Join(storage, "transcode")
				configured := filepath.Join(root, "playback")
				if err := os.MkdirAll(filepath.Join(storage, "current"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(storage, "current"), filepath.Join(root, "active")); err != nil {
					t.Fatal(err)
				}
				target := "active" + string(filepath.Separator) + ".." + string(filepath.Separator) + "transcode"
				if dotdotMode == "symlink-dotdot-absolute" {
					target = root + string(filepath.Separator) + target
				}
				if err := os.Symlink(target, configured); err != nil {
					t.Fatal(err)
				}
				segment := filepath.Join("session-1", "seg_000001.ts")
				if err := os.MkdirAll(filepath.Join(actual, "session-1"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(actual, segment), []byte("seed"), 0o600); err != nil {
					t.Fatal(err)
				}
				verify := func(p string) {
					t.Helper()
					data, err := os.ReadFile(filepath.Join(p, segment))
					if err != nil || string(data) != "seed" {
						t.Errorf("segment unreachable via %s: %v", p, err)
					}
				}
				verify(configured)

				t.Setenv("TMPDIR", tempDir)
				t.Setenv(cache.env, "")
				dir, fallbackFn := liveTVImageConfig(cache.env, cache.name, configured)
				if err := os.WriteFile(dir, []byte("blocked"), 0o600); err != nil {
					t.Fatal(err)
				}
				svc := channellogo.New(channellogo.Config{Dir: dir, FallbackDir: fallbackFn, Secret: "fixture"})
				err := svc.Start(t.Context())
				if err == nil {
					t.Cleanup(func() { _ = svc.Close() })
				}
				wantStart := dotdotMode == "symlink-dotdot-disjoint"
				if (err == nil) != wantStart {
					t.Errorf("cache started=%v (err=%v), want started=%v", err == nil, err, wantStart)
				}
				verify(actual)
				verify(configured)
			})
		}

		for _, usedMode := range []string{"path-used-temp", "path-used-playback", "path-used-disjoint"} {
			t.Run(cache.name+"/"+usedMode, func(t *testing.T) {
				root := t.TempDir()
				tmp := filepath.Join(root, "temp")
				cacheDir := filepath.Join(tmp, cache.name)
				playbackDir := filepath.Join(cacheDir, "transcode")
				link := filepath.Join(tmp, "active")
				if usedMode == "path-used-playback" {
					link = filepath.Join(root, "active")
					playbackDir = link + string(filepath.Separator) + ".." + string(filepath.Separator) + "temp" + string(filepath.Separator) + cache.name + string(filepath.Separator) + "transcode"
				} else {
					tmp = link + string(filepath.Separator) + ".."
					if usedMode == "path-used-disjoint" {
						playbackDir = filepath.Join(root, "work", "transcode")
					}
				}
				target := filepath.Join(root, "other", "current")
				if err := os.MkdirAll(target, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Join(root, "other", "temp", cache.name, "transcode"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, link); err != nil {
					t.Fatal(err)
				}
				segment := filepath.Join(playbackDir, "session-1", "seg_000001.ts")
				if err := os.MkdirAll(filepath.Dir(segment), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(segment, []byte("seed"), 0o600); err != nil {
					t.Fatal(err)
				}

				t.Setenv("TMPDIR", tmp)
				t.Setenv(cache.env, "")
				dir, fallbackFn := liveTVImageConfig(cache.env, cache.name, playbackDir)
				if err := os.WriteFile(dir, []byte("blocked"), 0o600); err != nil {
					t.Fatal(err)
				}
				svc := channellogo.New(channellogo.Config{Dir: dir, FallbackDir: fallbackFn, Secret: "fixture"})
				err := svc.Start(t.Context())
				if err == nil {
					t.Cleanup(func() { _ = svc.Close() })
				}
				wantStart := usedMode == "path-used-disjoint"
				if (err == nil) != wantStart {
					t.Errorf("cache started=%v (err=%v), want started=%v", err == nil, err, wantStart)
				}
				if data, readErr := os.ReadFile(segment); readErr != nil || string(data) != "seed" {
					t.Errorf("playback segment lost (cache start err=%v): %v", err, readErr)
				}
			})
		}
	}
}
