//go:build unix

package jellycompat

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/procgroup/procgrouptest"
)

// When the install's context ends, the runner stops the processes npm started
// as well, so it returns promptly, and its error says why the context ended.
func TestWebInstallCommandRunnerStopsTheTreeWhenTheInstallEnds(t *testing.T) {
	t.Parallel()
	build := procgrouptest.WriteWrapper(t, "npm")
	run := webInstallCommandRunner(t.TempDir(), "")
	timedOut := errors.New("the install timed out")
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)

	done := make(chan error, 1)
	go func() { done <- run(ctx, "", []string{build.Path}, "") }()
	pid := build.ChildPID(t)
	cancel(timedOut)

	select {
	case err := <-done:
		if !errors.Is(err, timedOut) {
			t.Fatalf("error %v does not name why the install ended", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the runner kept waiting for the build's child after the install ended")
	}
	procgrouptest.RequireExited(t, pid)
}

// npm can exit while webpack still runs and writes to its output. An install
// that ends after that still stops webpack, and the runner returns promptly.
func TestWebInstallCommandRunnerStopsTheTreeAfterTheCommandExited(t *testing.T) {
	t.Parallel()
	build := procgrouptest.WriteExitingWrapper(t, "npm")
	run := webInstallCommandRunner(t.TempDir(), "")
	timedOut := errors.New("the install timed out")
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)

	done := make(chan error, 1)
	go func() { done <- run(ctx, "", []string{build.Path}, "") }()
	leader, child := build.LeaderPID(t), build.ChildPID(t)
	procgrouptest.RequireExited(t, leader)
	cancel(timedOut)

	select {
	case err := <-done:
		if !errors.Is(err, timedOut) {
			t.Fatalf("error %v does not name why the install ended", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the runner kept waiting for the build's child after the install ended")
	}
	procgrouptest.RequireExited(t, child)
}

func parseEnvLines(raw string) map[string]string {
	env := map[string]string{}
	for _, line := range strings.Split(raw, "\n") {
		name, value, ok := strings.Cut(line, "=")
		if ok && name != "" {
			env[name] = value
		}
	}
	return env
}

func TestWebInstallCommandRunnerAllowlistsEnv(t *testing.T) {
	tmp := t.TempDir()
	cacheDir := filepath.Join(tmp, "npm-cache")
	preloadPath := filepath.Join(tmp, "cpu-limit.cjs")
	outPath := filepath.Join(tmp, "child.env")

	secrets := map[string]string{
		"DATABASE_URL":          "postgres://silo:secret@db.internal:5432/silo",
		"SECRET_KEY":            "super-secret-signing-key",
		"REDIS_URL":             "redis://:secret@redis.internal:6379/0",
		"AWS_SECRET_ACCESS_KEY": "aws-secret",
		"S3_SECRET_KEY":         "s3-secret",
		"SILO_INTERNAL_SECRET":  "silo-secret",
		"OPENAI_API_KEY":        "sk-test-secret",
		"NPM_TOKEN":             "npm-secret-token",
		"npm_config_password":   "npm-secret-password",
		"GITHUB_TOKEN":          "ghp-secret-token",
		"UNLISTED_SERVER_VAR":   "must-not-leak",
	}
	for k, v := range secrets {
		t.Setenv(k, v)
	}
	t.Setenv("npm_config_cache", "/host/should-not-win")
	t.Setenv("GIT_TERMINAL_PROMPT", "1")
	t.Setenv("NODE_OPTIONS", "--use-openssl-ca")

	allowed := map[string]string{
		"HOME":                   filepath.Join(tmp, "home"),
		"USER":                   "silo",
		"LOGNAME":                "silo",
		"TMPDIR":                 filepath.Join(tmp, "tmpdir"),
		"TEMP":                   filepath.Join(tmp, "temp"),
		"TMP":                    filepath.Join(tmp, "tmp"),
		"TZ":                     "UTC",
		"LANG":                   "C.UTF-8",
		"LC_ALL":                 "C.UTF-8",
		"SSL_CERT_FILE":          "/etc/ssl/certs/custom.pem",
		"SSL_CERT_DIR":           "/etc/ssl/certs",
		"NODE_EXTRA_CA_CERTS":    "/etc/ssl/certs/extra.pem",
		"GIT_SSL_CAINFO":         "/etc/ssl/certs/git-ca.pem",
		"GIT_SSL_CAPATH":         "/etc/ssl/certs/git",
		"HTTP_PROXY":             "http://proxy.example:8080",
		"HTTPS_PROXY":            "http://proxy.example:8443",
		"ALL_PROXY":              "socks5://proxy.example:1080",
		"NO_PROXY":               "localhost,127.0.0.1",
		"http_proxy":             "http://proxy.example:8080",
		"https_proxy":            "http://proxy.example:8443",
		"all_proxy":              "socks5://proxy.example:1080",
		"no_proxy":               "localhost",
		"npm_config_registry":    "https://registry.example/",
		"NPM_CONFIG_REGISTRY":    "https://registry.example/",
		"npm_config_proxy":       "http://npm-proxy.example:8080",
		"npm_config_https_proxy": "http://npm-proxy.example:8443",
		"npm_config_noproxy":     "localhost",
		"npm_config_cafile":      "/etc/ssl/certs/npm-ca.pem",
		"npm_config_strict_ssl":  "true",
	}
	for k, v := range allowed {
		t.Setenv(k, v)
	}

	run := webInstallCommandRunner(cacheDir, preloadPath)
	if err := run(t.Context(), "", []string{"/bin/sh", "-c", `exec env > "$1"`, "_", outPath}, ""); err != nil {
		t.Fatalf("webInstallCommandRunner: %v", err)
	}
	data, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read captured env: %v", err)
	}
	got := parseEnvLines(string(data))

	for k := range secrets {
		if val, leaked := got[k]; leaked {
			t.Errorf("secret/unlisted env %s leaked into installer subprocess (value %q)", k, val)
		}
	}
	if got["PATH"] == "" {
		t.Error("PATH was not forwarded to installer subprocess")
	}
	for k, want := range allowed {
		if got[k] != want {
			t.Errorf("allowlisted env %s = %q, want %q", k, got[k], want)
		}
	}
	if got["npm_config_cache"] != cacheDir {
		t.Errorf("npm_config_cache = %q, want %q", got["npm_config_cache"], cacheDir)
	}
	wantNodeOpts := webBuildNodeOptions("--use-openssl-ca", preloadPath)
	if got["NODE_OPTIONS"] != wantNodeOpts {
		t.Errorf("NODE_OPTIONS = %q, want %q", got["NODE_OPTIONS"], wantNodeOpts)
	}
	if got["GIT_TERMINAL_PROMPT"] != "0" {
		t.Errorf("GIT_TERMINAL_PROMPT = %q, want %q", got["GIT_TERMINAL_PROMPT"], "0")
	}
}

func TestCommandOutputAllowlistsEnv(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://silo:secret@db.internal:5432/silo")
	t.Setenv("SECRET_KEY", "super-secret-signing-key")
	t.Setenv("REDIS_URL", "redis://:secret@redis.internal:6379/0")
	t.Setenv("UNLISTED_SERVER_VAR", "must-not-leak")
	t.Setenv("SSL_CERT_FILE", "/etc/ssl/certs/custom.pem")
	t.Setenv("HTTPS_PROXY", "http://proxy.example:8443")
	t.Setenv("GIT_TERMINAL_PROMPT", "1")

	out, err := commandOutput(t.Context(), "", "env")
	if err != nil {
		t.Fatalf("commandOutput(env): %v", err)
	}
	got := parseEnvLines(out)

	for _, secret := range []string{"DATABASE_URL", "SECRET_KEY", "REDIS_URL", "UNLISTED_SERVER_VAR"} {
		if val, leaked := got[secret]; leaked {
			t.Errorf("secret/unlisted env %s leaked into commandOutput subprocess (value %q)", secret, val)
		}
	}
	if got["PATH"] == "" {
		t.Error("PATH was not forwarded to commandOutput subprocess")
	}
	if got["SSL_CERT_FILE"] != "/etc/ssl/certs/custom.pem" {
		t.Errorf("SSL_CERT_FILE = %q, want %q", got["SSL_CERT_FILE"], "/etc/ssl/certs/custom.pem")
	}
	if got["HTTPS_PROXY"] != "http://proxy.example:8443" {
		t.Errorf("HTTPS_PROXY = %q, want %q", got["HTTPS_PROXY"], "http://proxy.example:8443")
	}
	if got["GIT_TERMINAL_PROMPT"] != "0" {
		t.Errorf("GIT_TERMINAL_PROMPT = %q, want %q", got["GIT_TERMINAL_PROMPT"], "0")
	}
}

func TestInstallWebComponentAcceptsMatchingPinnedCommit(t *testing.T) {
	pinnedDefaultCommit, ok := pinnedWebCommits[normalizeWebVersion(config.DefaultJellyfinWebVersion)]
	if !ok {
		t.Fatalf("DefaultJellyfinWebVersion %q is missing from pinnedWebCommits", config.DefaultJellyfinWebVersion)
	}
	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeGit := filepath.Join(binDir, "git")
	if err := os.WriteFile(fakeGit, []byte("#!/bin/sh\necho "+pinnedDefaultCommit+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	root := filepath.Join(tmp, "install-root")
	var npmSteps []string
	_, err := InstallWebComponent(t.Context(), WebComponentInstallOptions{
		InstallRoot: root,
		Version:     config.DefaultJellyfinWebVersion,
		RunCommand: func(_ context.Context, dir string, argv []string, _ string) error {
			if len(argv) >= 2 && argv[0] == "git" && argv[1] == "clone" {
				srcDir := argv[len(argv)-1]
				seedWebSeekSources(t, srcDir)
				if err := os.WriteFile(filepath.Join(srcDir, "LICENSE"), []byte("GPL-2.0\n"), 0o644); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(srcDir, "package.json"), []byte("{}\n"), 0o644)
			}
			if len(argv) > 0 && argv[0] == webNPMExecutable {
				npmSteps = append(npmSteps, strings.Join(argv, " "))
				for _, arg := range argv {
					if arg == "build:production" {
						distDir := filepath.Join(dir, "dist")
						if err := os.MkdirAll(distDir, 0o755); err != nil {
							return err
						}
						return os.WriteFile(filepath.Join(distDir, "index.html"), []byte("<!doctype html>\n"), 0o644)
					}
				}
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("InstallWebComponent: %v", err)
	}
	status := webComponentStatus(root, ManagedWebInstallPath(root), config.DefaultJellyfinWebVersion, DefaultWebSourceURL)
	if status.WebState != WebComponentInstalled {
		t.Fatalf("status.WebState = %q, want %q", status.WebState, WebComponentInstalled)
	}
	if status.CommitSHA != pinnedDefaultCommit {
		t.Fatalf("status.CommitSHA = %q, want %q", status.CommitSHA, pinnedDefaultCommit)
	}
	if len(npmSteps) != 2 {
		t.Fatalf("npm steps = %v, want ci and build:production", npmSteps)
	}
}
