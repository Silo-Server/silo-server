package api

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/livetv/channellogo"
	"github.com/Silo-Server/silo-server/internal/livetv/hls"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/tv"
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
	resolvedTempRoot, err := filepath.EvalSymlinks(tempRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tempRoot)
	t.Setenv(ChannelLogoDirEnv, "")
	t.Setenv(ProgramImageDirEnv, "")
	t.Setenv(hls.ScratchDirEnv, "")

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
			cases := []struct {
				name         string
				envVal       string
				transcodeDir string
				wantDir      string
				wantFallback string
			}{
				{
					name:         "top-level mount gets temp fallback parent outside transcode dir",
					transcodeDir: "/transcode-ram",
					wantDir:      "/" + cache.name,
					wantFallback: resolvedTempRoot,
				},
				{
					name:         "trailing slash on top-level mount is cleaned",
					transcodeDir: "/transcode-ram/",
					wantDir:      "/" + cache.name,
					wantFallback: resolvedTempRoot,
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
					name:         "transcode dir equal to temp dir does not nest fallback inside transcode dir",
					transcodeDir: tempRoot,
					wantDir:      filepath.Join(filepath.Dir(tempRoot), cache.name),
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

	t.Run("non-directory intermediate components before dotdot are rejected", func(t *testing.T) {
		base := t.TempDir()
		resolvedBase, err := filepath.EvalSymlinks(base)
		if err != nil {
			t.Fatal(err)
		}
		sep := string(filepath.Separator)
		regFile := filepath.Join(base, "file")
		if err := os.WriteFile(regFile, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		linkToFile := filepath.Join(base, "link-to-file")
		if err := os.Symlink(regFile, linkToFile); err != nil {
			t.Fatal(err)
		}
		realDir := filepath.Join(base, "real-dir")
		otherDir := filepath.Join(base, "other-dir")
		if err := os.MkdirAll(realDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(otherDir, 0o700); err != nil {
			t.Fatal(err)
		}
		linkToDir := filepath.Join(base, "link-to-dir")
		if err := os.Symlink(realDir, linkToDir); err != nil {
			t.Fatal(err)
		}

		// Use raw concatenation instead of filepath.Join so ".." is preserved.
		cases := []struct {
			name         string
			transcodeDir string
			tmpDir       string
			wantFallback string
		}{
			{
				name:         "regular file before dotdot in TMPDIR rejected",
				transcodeDir: "/transcode-ram",
				tmpDir:       regFile + sep + ".." + sep + "other-dir",
				wantFallback: "",
			},
			{
				name:         "symlink to regular file before dotdot in TMPDIR rejected",
				transcodeDir: "/transcode-ram",
				tmpDir:       linkToFile + sep + ".." + sep + "other-dir",
				wantFallback: "",
			},
			{
				name:         "regular file before dotdot in transcode dir rejected",
				transcodeDir: regFile + sep + ".." + sep + "transcode",
				tmpDir:       otherDir,
				wantFallback: "",
			},
			{
				name:         "valid directory before dotdot in TMPDIR allowed",
				transcodeDir: "/transcode-ram",
				tmpDir:       realDir + sep + ".." + sep + "other-dir",
				wantFallback: filepath.Join(resolvedBase, "other-dir"),
			},
			{
				name:         "symlink to valid directory before dotdot in TMPDIR allowed",
				transcodeDir: "/transcode-ram",
				tmpDir:       linkToDir + sep + ".." + sep + "other-dir",
				wantFallback: filepath.Join(resolvedBase, "other-dir"),
			},
			{
				name:         "ordinary missing leaf in transcode dir still allowed",
				transcodeDir: filepath.Join(base, "absent-transcode"),
				tmpDir:       otherDir,
				wantFallback: filepath.Join(resolvedBase, "other-dir"),
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("TMPDIR", tc.tmpDir)
				t.Setenv(hls.ScratchDirEnv, "")
				for _, cache := range []struct{ env, name string }{
					{ChannelLogoDirEnv, "tv-channel-logos"},
					{ProgramImageDirEnv, "tv-program-images"},
				} {
					t.Setenv(cache.env, "")
					_, gotFallback := resolve(cache.env, cache.name, tc.transcodeDir)
					if gotFallback != tc.wantFallback {
						t.Errorf("%s: (%q, TMPDIR=%q) got fallback %q, want %q",
							cache.name, tc.transcodeDir, tc.tmpDir, gotFallback, tc.wantFallback)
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
		useProgramImageDir(t, filepath.Join(filepath.Dir(filepath.Clean(transcodeDir)), programImageDirName))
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
		var created []string
		for _, name := range []string{"tv-channel-logos", "tv-program-images"} {
			matches, globErr := filepath.Glob(filepath.Join(fallbackRoot, name+"-*"))
			if globErr != nil || len(matches) != 1 {
				t.Fatalf("expected one fresh fallback cache for %q under %q, got %v (err=%v)", name, fallbackRoot, matches, globErr)
			}
			created = append(created, matches[0])
			if _, err := os.Stat(filepath.Join(transcodeDir, name)); !os.IsNotExist(err) {
				t.Errorf("cache %q must not live inside transcode dir", name)
			}
		}
		// Orphaned transcode cleanup on transcodeDir must not affect either cache.
		if _, err := playback.CleanupOrphanedTranscodeDirs(transcodeDir, nil, 0); err != nil {
			t.Fatal(err)
		}
		for _, dir := range created {
			if _, err := os.Stat(dir); err != nil {
				t.Errorf("fallback cache %q disappeared after transcode cleanup: %v", dir, err)
			}
		}
		// Closing both services removes their ephemeral fallback directories.
		_ = closeLiveTVLogos(context.Background(), core)
		_ = closeLiveTVProgramImages(context.Background(), core)
		for _, dir := range created {
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Errorf("ephemeral fallback cache %q was not removed on Close", dir)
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
			if matches, _ := filepath.Glob(filepath.Join(fallbackRoot, name+"*")); len(matches) != 0 {
				t.Errorf("fallback cache %v should not be created when sibling works", matches)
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
			if matches, _ := filepath.Glob(filepath.Join(fallbackRoot, name+"*")); len(matches) != 0 {
				t.Errorf("fallback cache %v should not be created when explicit env dir is set", matches)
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

	t.Run("fallback isolates from transcode dir under TMPDIR cache name and preserves segments for both caches", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			build func(Dependencies, *liveTV) error
			start func(context.Context, *liveTV) error
			close func(context.Context, *liveTV) error
		}{
			{
				name:  "tv-channel-logos",
				build: buildLiveTVLogos,
				start: startLiveTVLogos,
				close: closeLiveTVLogos,
			},
			{
				name:  "tv-program-images",
				build: buildLiveTVProgramImages,
				start: startLiveTVProgramImages,
				close: closeLiveTVProgramImages,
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

// Live TV image fallback isolates itself in a fresh private directory under
// os.TempDir (removed on Close) while refusing to place that directory inside
// playback.transcode_dir or SILO_LIVETV_SCRATCH_DIR, preserving configured
// playback paths, live HLS scratch segments, and raw TMPDIR traversal across
// all symlink and nested-path layouts.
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
		kind channellogo.Kind
	}{
		{ChannelLogoDirEnv, "tv-channel-logos", channellogo.LogoKind},
		{ProgramImageDirEnv, "tv-program-images", channellogo.ProgramImageKind},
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
				t.Setenv(hls.ScratchDirEnv, "")
				t.Setenv(cache.env, "")
				dir, fallbackFn := liveTVImageConfig(cache.env, cache.name, configured)
				if err := os.WriteFile(dir, []byte("blocked"), 0o600); err != nil {
					t.Fatal(err)
				}
				svc := channellogo.New(channellogo.Config{Kind: cache.kind, Dir: dir, FallbackParent: fallbackFn, Secret: "fixture"})
				err := svc.Start(t.Context())
				if err == nil {
					t.Cleanup(func() { _ = svc.Close() })
				}
				switch mode {
				case "resolved-out", "dangling":
					if err == nil {
						t.Errorf("mode %s must reject fallback inside transcode dir or dangling symlink", mode)
					}
				case "disjoint":
					if err != nil {
						t.Errorf("disjoint fallback failed: %v", err)
					}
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
				if err := os.MkdirAll(tempDir, 0o700); err != nil {
					t.Fatal(err)
				}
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
				t.Setenv(hls.ScratchDirEnv, "")
				t.Setenv(cache.env, "")
				dir, fallbackFn := liveTVImageConfig(cache.env, cache.name, configured)
				if err := os.WriteFile(dir, []byte("blocked"), 0o600); err != nil {
					t.Fatal(err)
				}
				svc := channellogo.New(channellogo.Config{Kind: cache.kind, Dir: dir, FallbackParent: fallbackFn, Secret: "fixture"})
				err := svc.Start(t.Context())
				if err == nil {
					t.Cleanup(func() { _ = svc.Close() })
				} else if dotdotMode == "symlink-dotdot-disjoint" {
					t.Errorf("disjoint fallback failed: %v", err)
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
				t.Setenv(hls.ScratchDirEnv, "")
				t.Setenv(cache.env, "")
				dir, fallbackFn := liveTVImageConfig(cache.env, cache.name, playbackDir)
				if err := os.WriteFile(dir, []byte("blocked"), 0o600); err != nil {
					t.Fatal(err)
				}
				svc := channellogo.New(channellogo.Config{Kind: cache.kind, Dir: dir, FallbackParent: fallbackFn, Secret: "fixture"})
				err := svc.Start(t.Context())
				if err == nil {
					t.Cleanup(func() { _ = svc.Close() })
				} else if usedMode == "path-used-disjoint" {
					t.Errorf("disjoint fallback failed: %v", err)
				}
				if data, readErr := os.ReadFile(segment); readErr != nil || string(data) != "seed" {
					t.Errorf("playback segment lost (cache start err=%v): %v", err, readErr)
				}
			})
		}

		for _, otherMode := range []string{"scratch", "scratch-contains-temp", "scratch-disjoint", "temp-hop", "temp-dotdot", "temp-disjoint"} {
			t.Run(cache.name+"/"+otherMode, func(t *testing.T) {
				root := t.TempDir()
				tempDir := filepath.Join(root, "temp")
				cacheDir := filepath.Join(tempDir, cache.name)
				playbackDir := filepath.Join(root, "work", "transcode")
				if err := os.MkdirAll(playbackDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(tempDir, 0o700); err != nil {
					t.Fatal(err)
				}
				scratch := filepath.Join(root, "live")
				switch otherMode {
				case "scratch":
					scratch = filepath.Join(cacheDir, "live")
				case "scratch-contains-temp":
					scratch = tempDir
				case "temp-dotdot":
					target := filepath.Join(cacheDir, "current")
					if err := os.MkdirAll(target, 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(target, filepath.Join(tempDir, "active")); err != nil {
						t.Fatal(err)
					}
					tempDir = filepath.Join(tempDir, "active") + string(filepath.Separator) + ".."
				case "temp-hop", "temp-disjoint":
					parent := cacheDir
					if otherMode == "temp-disjoint" {
						parent = filepath.Join(root, "other")
					}
					if err := os.MkdirAll(parent, 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(tempDir, filepath.Join(parent, "alias")); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(filepath.Join(parent, "alias"), filepath.Join(root, "active")); err != nil {
						t.Fatal(err)
					}
					tempDir = filepath.Join(root, "active")
				}

				t.Setenv("TMPDIR", tempDir)
				t.Setenv(hls.ScratchDirEnv, scratch)
				t.Setenv(cache.env, "")

				live := hls.NewScratch(hls.DefaultScratchRoot(playbackDir), nil, nil)
				if err := live.WipeOrphans(); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = live.Close() })
				instances, err := filepath.Glob(filepath.Join(scratch, "i-*"))
				if err != nil || len(instances) != 1 {
					t.Fatalf("instances = %v (err=%v)", instances, err)
				}
				segment := filepath.Join(instances[0], "ingest", "main", "1", "seg_000001.ts")
				if err := os.MkdirAll(filepath.Dir(segment), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(segment, []byte("seed"), 0o600); err != nil {
					t.Fatal(err)
				}
				beforeTmp, err := os.Stat(os.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				tempFile, err := os.CreateTemp("", "disposable-*")
				if err != nil {
					t.Fatal(err)
				}
				if err := tempFile.Close(); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Remove(tempFile.Name()) })

				dir, fallbackFn := liveTVImageConfig(cache.env, cache.name, playbackDir)
				if err := os.WriteFile(dir, []byte("blocked"), 0o600); err != nil {
					t.Fatal(err)
				}
				svc := channellogo.New(channellogo.Config{Kind: cache.kind, Dir: dir, FallbackParent: fallbackFn, Secret: "fixture"})
				startErr := svc.Start(t.Context())
				if startErr == nil {
					t.Cleanup(func() { _ = svc.Close() })
				}
				switch otherMode {
				case "scratch-contains-temp":
					if startErr == nil {
						t.Errorf("fallback must be rejected when TMPDIR is inside SILO_LIVETV_SCRATCH_DIR")
					}
				case "scratch-disjoint", "temp-disjoint":
					if startErr != nil {
						t.Fatalf("disjoint fallback failed: %v", startErr)
					}
				}
				if data, err := os.ReadFile(segment); err != nil || string(data) != "seed" {
					t.Errorf("live segment lost (cache start err=%v): %v", startErr, err)
				}
				if afterTmp, err := os.Stat(os.TempDir()); err != nil || !os.SameFile(beforeTmp, afterTmp) {
					t.Errorf("TMPDIR lost (cache start err=%v): %v", startErr, err)
				}
				if _, err := os.Stat(tempFile.Name()); err != nil {
					t.Errorf("temporary file unreachable: %v", err)
				}
			})
		}
	}
}

// useProgramImageDir has the test's default program image folder be dir.
func useProgramImageDir(t *testing.T, dir string) {
	t.Helper()
	before := defaultProgramImageDir
	defaultProgramImageDir = dir
	t.Cleanup(func() { defaultProgramImageDir = before })
}

// The folder is the environment's, else the setting's, else the default in
// Silo's data directory, and the status says which, what is in use and what
// waits for a restart. What a server left beside its transcode directory
// before the setting goes at the next start; a folder an administrator left is
// not touched.
func TestProgramImagesUseTheFolderTheSettingsName(t *testing.T) {
	root := t.TempDir()
	data, chosen, named := filepath.Join(root, "data", "images"), filepath.Join(root, "chosen"), filepath.Join(root, "named")
	useProgramImageDir(t, data)
	t.Setenv(ChannelLogoDirEnv, "")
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
	cfg.Playback.TranscodeDir = filepath.Join(root, "scratch", "transcode")
	former := filepath.Join(root, "scratch", programImageDirName)
	picture := filepath.Join(former, "ab", "ab"+strings.Repeat("0", 30)+".320.webp")
	for name, c := range map[string]struct {
		setting, env string
		dir          string
		source       tv.ProgramImageDirSource
	}{
		"default":     {dir: data, source: tv.ProgramImageDirDefault},
		"setting":     {setting: chosen, dir: chosen, source: tv.ProgramImageDirSetting},
		"environment": {setting: chosen, env: named, dir: named, source: tv.ProgramImageDirEnvironment},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(ProgramImageDirEnv, c.env)
			if err := os.MkdirAll(filepath.Dir(picture), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(picture, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			settings := tv.DefaultSettings()
			settings.ProgramImageDir = c.setting
			core := &liveTV{Settings: func(context.Context) (tv.Settings, error) { return settings, nil }}
			if err := buildLiveTVProgramImages(Dependencies{DB: pool, SecretCipher: cipher, Config: cfg}, core); err != nil {
				t.Fatal(err)
			}
			if err := startLiveTVProgramImages(t.Context(), core); err != nil || core.programImages == nil {
				t.Fatalf("start: %v", err)
			}
			t.Cleanup(func() { _ = closeLiveTVProgramImages(context.Background(), core) })
			status, err := core.programImagesPart.ProgramImageStatus(t.Context(), settings)
			if err != nil || !status.Running || status.Dir != c.dir || status.DirSource != c.source || status.RestartRequired ||
				status.DirLocked != (c.env != "") || status.Storage != tv.ProgramImagesOnServer {
				t.Errorf("status %+v, %v; want %s from %s", status, err, c.dir, c.source)
			}
			if _, err := os.Stat(former); os.IsNotExist(err) != (c.env == "") {
				t.Errorf("the former folder: %v", err)
			}
			changed := settings
			changed.ProgramImageDir = filepath.Join(root, "another")
			if status, err := core.programImagesPart.ProgramImageStatus(t.Context(), changed); err != nil || status.RestartRequired != (c.env == "") {
				t.Errorf("with another folder set: restart required %v, %v", status.RestartRequired, err)
			}
			// A bucket that is not there is the server.
			changed = settings
			changed.ProgramImageStorage = tv.ProgramImagesInBucket
			if status, err := core.programImagesPart.ProgramImageStatus(t.Context(), changed); err != nil || status.RestartRequired || status.BucketAvailable {
				t.Errorf("with a bucket set and none there: %+v, %v", status, err)
			}
		})
	}
}

// programImagesAt starts the program images part with settings, as a server
// does, and answers it with its status.
func programImagesAt(t *testing.T, transcodeDir string, read func(context.Context) (tv.Settings, error)) *liveTV {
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
	core := &liveTV{Settings: read}
	if err := buildLiveTVProgramImages(Dependencies{DB: pool, SecretCipher: cipher, Config: cfg}, core); err != nil {
		t.Fatal(err)
	}
	if err := startLiveTVProgramImages(t.Context(), core); err != nil || core.programImages == nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { _ = closeLiveTVProgramImages(context.Background(), core) })
	return core
}

// writeProgramImage saves a picture of size bytes in dir as the cache does.
func writeProgramImage(t *testing.T, dir, digest string, size int64) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, digest[:2]), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, edge := range channellogo.ProgramImageKind.Sizes {
		name := filepath.Join(dir, digest[:2], digest+"."+strconv.Itoa(edge)+".webp")
		if err := os.WriteFile(name, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(name, size/3); err != nil {
			t.Fatal(err)
		}
	}
}

// A restart keeps what was saved: under a limit above the default one, where
// the former folder is the one in use by another path, and in a folder an
// administrator chose while the settings cannot be read.
func TestARestartKeepsTheSavedProgramImages(t *testing.T) {
	t.Setenv(ProgramImageDirEnv, "")
	digests := []string{"aa" + strings.Repeat("0", 30), "bb" + strings.Repeat("0", 30)}
	settings := tv.DefaultSettings()
	read := func(context.Context) (tv.Settings, error) { return settings, nil }

	t.Run("limit", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "images")
		useProgramImageDir(t, dir)
		for _, digest := range digests {
			writeProgramImage(t, dir, digest, tv.DefaultProgramImageBytes/3*2) // sparse
		}
		settings := settings
		settings.ProgramImageMaxBytes = 4 * tv.DefaultProgramImageBytes
		core := programImagesAt(t, filepath.Join(t.TempDir(), "transcode"), func(context.Context) (tv.Settings, error) { return settings, nil })
		if n, _, err := core.programImages.Usage(t.Context()); err != nil || n != 2 {
			t.Errorf("%d images after a restart, %v; want both, which fit the limit", n, err)
		}
	})
	t.Run("same folder", func(t *testing.T) {
		root := t.TempDir()
		real := filepath.Join(root, "config")
		if err := os.Mkdir(real, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(real, filepath.Join(root, "data")); err != nil {
			t.Fatal(err)
		}
		useProgramImageDir(t, filepath.Join(root, "data", programImageDirName))
		writeProgramImage(t, filepath.Join(real, programImageDirName), digests[0], 30)
		programImagesAt(t, filepath.Join(real, "transcode"), read)
		if _, err := os.Stat(filepath.Join(real, programImageDirName, "aa", digests[0]+".320.webp")); err != nil {
			t.Errorf("the folder in use was cleared as the former one: %v", err)
		}
	})
	t.Run("settings unread", func(t *testing.T) {
		root := t.TempDir()
		useProgramImageDir(t, filepath.Join(root, "data"))
		chosen := filepath.Join(root, programImageDirName)
		writeProgramImage(t, chosen, digests[0], 30)
		programImagesAt(t, filepath.Join(root, "transcode"), func(context.Context) (tv.Settings, error) { return tv.Settings{}, errors.New("no database") })
		if _, err := os.Stat(filepath.Join(chosen, "aa", digests[0]+".320.webp")); err != nil {
			t.Errorf("a folder the settings may name was cleared: %v", err)
		}
	})
}
