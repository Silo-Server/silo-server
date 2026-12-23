package jellycompat

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
)

func seedWebSeekSources(t *testing.T, root string) {
	t.Helper()
	for fixture, path := range map[string]string{"playbackmanager.js": webPlaybackManagerSource, "htmlvideo.js": webHTMLVideoPlayerSource} {
		data, err := os.ReadFile(filepath.Join("testdata", "web-seek-reanchor", fixture))
		if err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestManagedWebSeekPatchBehavior(t *testing.T) {
	root := t.TempDir()
	seedWebSeekSources(t, root)
	if err := patchManagedWebSources(root); err != nil {
		t.Fatal(err)
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js required to execute upstream Jellyfin Web seek logic")
	}
	cmd := exec.CommandContext(t.Context(), node, "testdata/web-seek-reanchor/behavior.cjs", filepath.Join(root, webPlaybackManagerSource), filepath.Join(root, webHTMLVideoPlayerSource))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("patched upstream behavior: %v\n%s", err, out)
	}
}

func TestInstallWebComponentRejectsUnsafeVersion(t *testing.T) {
	root := t.TempDir()
	_, err := InstallWebComponent(context.Background(), WebComponentInstallOptions{
		InstallRoot: root,
		Version:     "10.11.6;touch-bad",
		RunCommand: func(context.Context, string, []string, string) error {
			t.Fatal("RunCommand should not be called for an invalid version")
			return nil
		},
	})
	if err == nil {
		t.Fatal("InstallWebComponent returned nil error for invalid version")
	}
}

func TestInstallWebComponentRejectsUnofficialSource(t *testing.T) {
	root := t.TempDir()
	_, err := InstallWebComponent(context.Background(), WebComponentInstallOptions{
		InstallRoot: root,
		Version:     "10.11.6",
		SourceURL:   "https://example.test/jellyfin-web.git",
		RunCommand: func(context.Context, string, []string, string) error {
			t.Fatal("RunCommand should not be called for an invalid source URL")
			return nil
		},
	})
	if err == nil {
		t.Fatal("InstallWebComponent returned nil error for unofficial source URL")
	}
}

func createWebFixtureGitRepo(t *testing.T, tag string) (string, string) {
	t.Helper()
	repoDir := t.TempDir()
	seedWebSeekSources(t, repoDir)
	if err := os.WriteFile(filepath.Join(repoDir, "LICENSE"), []byte("GPL-2.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "package.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = repoDir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-q")
	runGit("add", ".")
	runGit("-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "fixture")
	runGit("tag", tag)
	return repoDir, runGit("rev-parse", "HEAD")
}

func webInstallFixtureRunner(repoDir string, npmCalled *bool) func(context.Context, string, []string, string) error {
	return func(ctx context.Context, dir string, argv []string, _ string) error {
		if len(argv) >= 2 && argv[0] == "git" && argv[1] == "clone" {
			args := append([]string{"-c", "protocol.file.allow=always"}, argv[1:]...)
			for i, arg := range args {
				if arg == DefaultWebSourceURL {
					args[i] = "file://" + repoDir
				}
			}
			cmd := exec.CommandContext(ctx, "git", args...)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
			if out, err := cmd.CombinedOutput(); err != nil {
				return errors.New(strings.TrimSpace(string(out)))
			}
			return nil
		}
		if len(argv) > 0 && argv[0] == webNPMExecutable {
			*npmCalled = true
			for _, arg := range argv {
				if arg == "build:production" {
					distDir := filepath.Join(dir, "dist")
					if err := os.MkdirAll(distDir, 0o755); err != nil {
						return err
					}
					return os.WriteFile(filepath.Join(distDir, "index.html"), []byte("<!doctype html>\n"), 0o644)
				}
			}
			return nil
		}
		return nil
	}
}

func TestInstallWebComponentRejectsMismatchedPinnedCommit(t *testing.T) {
	version := config.DefaultJellyfinWebVersion
	repoDir, _ := createWebFixtureGitRepo(t, "v"+version)
	root := t.TempDir()
	var npmCalled bool

	_, err := InstallWebComponent(t.Context(), WebComponentInstallOptions{
		InstallRoot: root,
		Version:     version,
		RunCommand:  webInstallFixtureRunner(repoDir, &npmCalled),
	})
	if err == nil {
		t.Fatalf("InstallWebComponent(%q) succeeded for unverified commit; want pin mismatch error", version)
	}
	if !strings.Contains(err.Error(), "expected pinned commit") {
		t.Fatalf("InstallWebComponent(%q) error = %v, want pinned commit mismatch", version, err)
	}
	if npmCalled {
		t.Fatal("npm ran despite commit pin mismatch")
	}
	status := webComponentStatus(root, ManagedWebInstallPath(root), version, DefaultWebSourceURL)
	if status.WebState != WebComponentFailed {
		t.Fatalf("status.WebState = %q, want %q", status.WebState, WebComponentFailed)
	}
	entries, readErr := os.ReadDir(root)
	if readErr != nil {
		t.Fatalf("read install root: %v", readErr)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".install-") {
			t.Fatalf("temporary install workspace %q was not cleaned up", entry.Name())
		}
	}
}
