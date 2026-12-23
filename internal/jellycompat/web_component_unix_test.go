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
