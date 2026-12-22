package jellycompat

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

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

func TestManagedWebSeekPatchRejectsIncompatibleSources(t *testing.T) {
	for _, mode := range []string{"missing", "ambiguous", "already patched"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			seedWebSeekSources(t, root)
			manager := filepath.Join(root, webPlaybackManagerSource)
			player := filepath.Join(root, webHTMLVideoPlayerSource)
			original, err := os.ReadFile(manager)
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "missing":
				if err := os.WriteFile(player, []byte("upstream changed"), 0o644); err != nil {
					t.Fatal(err)
				}
			case "ambiguous":
				data, err := os.ReadFile(player)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(player, append(data, data...), 0o644); err != nil {
					t.Fatal(err)
				}
			case "already patched":
				if err := patchManagedWebSources(root); err != nil {
					t.Fatal(err)
				}
				original, err = os.ReadFile(manager)
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := patchManagedWebSources(root); err == nil || !strings.Contains(err.Error(), "incompatible upstream source") {
				t.Fatalf("got %v", err)
			}
			after, err := os.ReadFile(manager)
			if err != nil || string(after) != string(original) {
				t.Fatal("failed validation partially modified source")
			}
		})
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

func TestBeginWebOperationRejectsFreshMalformedLock(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("mkdir root: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, webInstallLock), []byte("installing"), 0o644); err != nil {
		t.Fatalf("write malformed lock: %v", err)
	}
	defer clearWebInstallState(root)

	_, err := beginWebOperation(root, WebComponentOperationInstall)
	if !errors.Is(err, ErrWebComponentOperationActive) {
		t.Fatalf("beginWebOperation error = %v, want ErrWebComponentOperationActive", err)
	}
}

func TestBeginWebOperationRejectsLiveProcessLock(t *testing.T) {
	root := t.TempDir()
	host, _ := os.Hostname()
	live := WebComponentOperationStatus{
		ID:        "install-live",
		Kind:      WebComponentOperationInstall,
		State:     WebComponentOperationRunning,
		PID:       os.Getpid(),
		Process:   currentProcessToken(),
		Host:      host,
		StartedAt: "2026-06-07T00:00:00Z",
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("mkdir root: %v", err)
	}
	if err := writeWebOperationLock(root, live); err != nil {
		t.Fatalf("write live lock: %v", err)
	}
	defer clearWebInstallState(root)

	_, err := beginWebOperation(root, WebComponentOperationRemove)
	if !errors.Is(err, ErrWebComponentOperationActive) {
		t.Fatalf("beginWebOperation error = %v, want ErrWebComponentOperationActive", err)
	}
}

func writeWebOperationLock(root string, op WebComponentOperationStatus) error {
	data, err := json.Marshal(op)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(root, webInstallLock), data, 0o644)
}

func TestFinishWebOperationDoesNotClearDifferentLock(t *testing.T) {
	root := t.TempDir()
	first, err := beginWebOperation(root, WebComponentOperationInstall)
	if err != nil {
		t.Fatalf("begin first operation: %v", err)
	}
	second := WebComponentOperationStatus{
		ID:        "remove-new",
		Kind:      WebComponentOperationRemove,
		State:     WebComponentOperationRunning,
		PID:       os.Getpid(),
		Process:   currentProcessToken(),
		StartedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if err := writeWebOperationLock(root, second); err != nil {
		t.Fatalf("replace lock: %v", err)
	}

	finishWebOperation(root, first.ID, nil)

	current := readWebOperationState(root)
	if current == nil || current.ID != second.ID {
		t.Fatalf("current lock = %+v, want second operation lock", current)
	}
	clearWebInstallState(root)
}

// The CPU-limit preload keeps the host's own NODE_OPTIONS (the container image
// sets --use-openssl-ca) and survives an install root Node would otherwise
// split or misread: Node takes a double-quoted value with backslash escapes.
func TestWebBuildNodeOptions(t *testing.T) {
	for _, tc := range []struct{ existing, path, want string }{
		{"", "/config/jf/silo-build-cpu-limit.cjs", `--require "/config/jf/silo-build-cpu-limit.cjs"`},
		{"--use-openssl-ca", `/my "web" dir\x/p.cjs`, `--use-openssl-ca --require "/my \"web\" dir\\x/p.cjs"`},
	} {
		if got := webBuildNodeOptions(tc.existing, tc.path); got != tc.want {
			t.Errorf("webBuildNodeOptions(%q, %q) = %q, want %q", tc.existing, tc.path, got, tc.want)
		}
	}
}

// A background install runs under the server's lifetime context, so a server
// shutdown stops the build instead of leaving it running in its own process
// group.
func TestStartWebComponentInstallStopsWhenTheServerStops(t *testing.T) {
	serverCtx, stopServer := context.WithCancel(context.Background())
	defer stopServer()
	started := make(chan struct{})
	var startOnce sync.Once
	ended := make(chan WebComponentOperationStatus, 1)
	_, err := StartWebComponentInstall(serverCtx, WebComponentInstallOptions{
		InstallRoot: t.TempDir(),
		SourceURL:   DefaultWebSourceURL,
		Version:     "12.1",
		RunCommand: func(ctx context.Context, _ string, _ []string, _ string) error {
			startOnce.Do(func() { close(started) })
			<-ctx.Done()
			return ctx.Err()
		},
		OnProgress: func(status WebComponentOperationStatus) {
			if status.State != WebComponentOperationRunning {
				select {
				case ended <- status:
				default:
				}
			}
		},
	}, nil)
	if err != nil {
		t.Fatalf("StartWebComponentInstall: %v", err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("install never ran a command")
	}
	stopServer()
	select {
	case status := <-ended:
		if status.State != WebComponentOperationFailed {
			t.Fatalf("install ended %q after the server stopped, want %q", status.State, WebComponentOperationFailed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("install still running 5s after the server stopped")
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

func TestInstallWebComponentAllowsUnpinnedCustomVersion(t *testing.T) {
	const customVersion = "99.0.1"
	repoDir, wantSHA := createWebFixtureGitRepo(t, "v"+customVersion)
	root := t.TempDir()
	var npmCalled bool

	_, err := InstallWebComponent(t.Context(), WebComponentInstallOptions{
		InstallRoot: root,
		Version:     customVersion,
		RunCommand:  webInstallFixtureRunner(repoDir, &npmCalled),
	})
	if err != nil {
		t.Fatalf("InstallWebComponent(%q): %v", customVersion, err)
	}
	if !npmCalled {
		t.Fatal("expected npm commands to run for custom version install")
	}
	status := webComponentStatus(root, ManagedWebInstallPath(root), customVersion, DefaultWebSourceURL)
	if status.WebState != WebComponentInstalled {
		t.Fatalf("status.WebState = %q, want %q", status.WebState, WebComponentInstalled)
	}
	if status.CommitSHA != wantSHA {
		t.Fatalf("status.CommitSHA = %q, want %q", status.CommitSHA, wantSHA)
	}
}

func TestSelectPinnedCompatibleWebVersionSkipsUnpinnedReleases(t *testing.T) {
	got, err := selectPinnedCompatibleWebVersion("12.1.0", []string{"12.1", "12.1.1", "12.5"})
	if err != nil {
		t.Fatalf("selectPinnedCompatibleWebVersion: %v", err)
	}
	if got != "12.1" {
		t.Fatalf("selectPinnedCompatibleWebVersion = %q, want %q", got, "12.1")
	}
	if _, err := selectPinnedCompatibleWebVersion("12.1.0", []string{"12.1.1", "12.5"}); err == nil {
		t.Fatal("selectPinnedCompatibleWebVersion succeeded with only unpinned releases; want error")
	}
}

func TestReinstallWebComponentKeepsCurrentUntilActivation(t *testing.T) {
	const version = "99.0.1"
	repo, _ := createWebFixtureGitRepo(t, "v"+version)
	root := t.TempDir()
	var npmCalled bool
	opts := WebComponentInstallOptions{InstallRoot: root, Version: version, RunCommand: webInstallFixtureRunner(repo, &npmCalled)}
	if _, err := InstallWebComponent(t.Context(), opts); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(root, "current", "index.html")
	if err := os.WriteFile(index, []byte("previous build"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Block the temporary symlink so activation fails after staging.
	blocker := filepath.Join(root, ".current-next", "occupied")
	if err := os.MkdirAll(blocker, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallWebComponent(t.Context(), opts); err == nil {
		t.Fatal("activation unexpectedly succeeded")
	}
	if data, err := os.ReadFile(index); err != nil || string(data) != "previous build" {
		t.Fatalf("failed activation changed the active release: %q, %v", data, err)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if status, err := InstallWebComponent(t.Context(), opts); err != nil || status.InstalledVersion != version {
			t.Fatalf("reinstall version = %q, err = %v", status.InstalledVersion, err)
		}
		if data, err := os.ReadFile(index); err != nil || string(data) == "previous build" {
			t.Fatalf("new release unavailable: %q, %v", data, err)
		}
	}
	if err := RemoveWebComponent(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(root, "current")); !os.IsNotExist(err) {
		t.Fatalf("current remains after uninstall: %v", err)
	}
}
