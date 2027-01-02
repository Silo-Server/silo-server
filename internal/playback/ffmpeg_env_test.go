package playback

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type fakeFFmpegEnv struct {
	vars   map[string]string
	files  map[string]bool
	warned sync.Map
}

func (e *fakeFFmpegEnv) environment() ffmpegEnvironment {
	return ffmpegEnvironment{
		lookup: func(key string) (string, bool) {
			v, ok := e.vars[key]
			return v, ok
		},
		set:    func(key, value string) { e.vars[key] = value },
		unset:  func(key string) { delete(e.vars, key) },
		exists: func(path string) bool { return e.files[path] },
		warned: &e.warned,
	}
}

func TestPrepareFFmpegEnvironment(t *testing.T) {
	const legacyRuntime = siloFFmpegLibDir + "/libmfxhw64.so.1"
	for _, tc := range []struct {
		name  string
		vars  map[string]string
		files []string
		want  map[string]string
		logs  []string
	}{
		{
			name:  "image defaults are left alone",
			vars:  map[string]string{oneVPLSearchPathVar: siloFFmpegLibDir},
			files: []string{legacyRuntime},
			want:  map[string]string{oneVPLSearchPathVar: siloFFmpegLibDir},
		},
		{
			name:  "legacy runtime made reachable outside the image",
			vars:  map[string]string{},
			files: []string{legacyRuntime},
			want:  map[string]string{oneVPLSearchPathVar: siloFFmpegLibDir},
			logs:  []string{"level=INFO", oneVPLSearchPathVar},
		},
		{
			name: "no silo-ffmpeg, no search path",
			vars: map[string]string{},
			want: map[string]string{},
		},
		{
			name:  "an operator's search path is kept",
			vars:  map[string]string{oneVPLSearchPathVar: "/opt/intel/custom"},
			files: []string{legacyRuntime},
			want:  map[string]string{oneVPLSearchPathVar: "/opt/intel/custom"},
		},
		{
			name: "old driver directory alone is dropped",
			vars: map[string]string{libvaDriversPathVar: oldPackageDriverDir},
			want: map[string]string{},
			logs: []string{"level=WARN", libvaDriversPathVar, oldPackageDriverDir},
		},
		{
			name:  "old driver directory dropped, others kept",
			vars:  map[string]string{libvaDriversPathVar: oldPackageDriverDir + "/:/usr/local/lib/dri"},
			files: []string{"/usr/local/lib/dri"},
			want:  map[string]string{libvaDriversPathVar: "/usr/local/lib/dri"},
			logs:  []string{"level=WARN", libvaDriversPathVar},
		},
		{
			name: "old driver directory with an empty entry leaves no empty path",
			vars: map[string]string{libvaDriversPathVar: oldPackageDriverDir + ":"},
			want: map[string]string{},
			logs: []string{"level=WARN", libvaDriversPathVar},
		},
		{
			name:  "old driver directory kept where it exists",
			vars:  map[string]string{libvaDriversPathVar: oldPackageDriverDir},
			files: []string{oldPackageDriverDir},
			want:  map[string]string{libvaDriversPathVar: oldPackageDriverDir},
		},
		{
			name: "old driver-name variable is carried over",
			vars: map[string]string{oldPackageDriverNameVar: "i965"},
			want: map[string]string{oldPackageDriverNameVar: "i965", libvaDriverNameVar: "i965"},
			logs: []string{"level=WARN", oldPackageDriverNameVar, libvaDriverNameVar},
		},
		{
			name: "standard driver name wins",
			vars: map[string]string{oldPackageDriverNameVar: "i965", libvaDriverNameVar: "iHD"},
			want: map[string]string{oldPackageDriverNameVar: "i965", libvaDriverNameVar: "iHD"},
			logs: []string{"level=WARN", oldPackageDriverNameVar, "ignored"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := &fakeFFmpegEnv{vars: tc.vars, files: map[string]bool{}}
			for _, f := range tc.files {
				env.files[f] = true
			}
			var out bytes.Buffer
			prepareFFmpegEnvironment(slog.New(slog.NewTextHandler(&out, nil)), env.environment())
			if len(env.vars) != len(tc.want) {
				t.Fatalf("environment = %v, want %v", env.vars, tc.want)
			}
			for k, v := range tc.want {
				if env.vars[k] != v {
					t.Fatalf("environment = %v, want %v", env.vars, tc.want)
				}
			}
			for _, want := range tc.logs {
				if !strings.Contains(out.String(), want) {
					t.Fatalf("log %q lacks %q", out.String(), want)
				}
			}
			if len(tc.logs) == 0 && out.Len() != 0 {
				t.Fatalf("logged %q for an environment that needed nothing", out.String())
			}
			// A second pass, as a node's next config load makes, changes and
			// logs nothing more.
			out.Reset()
			prepareFFmpegEnvironment(slog.New(slog.NewTextHandler(&out, nil)), env.environment())
			if out.Len() != 0 {
				t.Fatalf("second pass logged %q", out.String())
			}
		})
	}
}

func TestPrepareFFmpegEnvironmentGPUCache(t *testing.T) {
	writableHome := t.TempDir()

	t.Run("pre-creates subdirs and sets defaults with unwritable HOME", func(t *testing.T) {
		for _, home := range []string{"", "/", "/nonexistent"} {
			t.Run("home="+home, func(t *testing.T) {
				cacheRoot := filepath.Join(t.TempDir(), "gpu-cache")
				vars := map[string]string{}
				if home != "" {
					vars[homeEnvVar] = home
				}
				env := ffmpegEnvironment{
					lookup:      func(k string) (string, bool) { v, ok := vars[k]; return v, ok },
					set:         func(k, v string) { vars[k] = v },
					unset:       func(k string) { delete(vars, k) },
					exists:      func(string) bool { return false },
					mkdirAll:    os.MkdirAll,
					writableDir: isWritableDir,
					gpuCacheDir: func() string { return cacheRoot },
					warned:      &sync.Map{},
				}

				var out bytes.Buffer
				prepareFFmpegEnvironment(slog.New(slog.NewTextHandler(&out, nil)), env)

				for _, sub := range []string{"neo", "mesa", "cuda", "libplacebo", "xdg"} {
					info, err := os.Stat(filepath.Join(cacheRoot, sub))
					if err != nil || !info.IsDir() {
						t.Fatalf("expected subdirectory %q to be pre-created: %v", sub, err)
					}
				}
				want := map[string]string{
					neoCachePersistentVar:  "1",
					neoCacheDirVar:         filepath.Join(cacheRoot, "neo"),
					clCacheDirVar:          filepath.Join(cacheRoot, "neo"),
					mesaShaderCacheDirVar:  filepath.Join(cacheRoot, "mesa"),
					mesaShaderCacheDisable: "false",
					cudaCachePathVar:       filepath.Join(cacheRoot, "cuda"),
					cudaCacheMaxSizeVar:    defaultCUDACacheMaxBytes,
					xdgCacheHomeVar:        filepath.Join(cacheRoot, "xdg"),
				}
				for k, wantVal := range want {
					if vars[k] != wantVal {
						t.Fatalf("%s = %q, want %q", k, vars[k], wantVal)
					}
				}
			})
		}
	})

	t.Run("preserves writable HOME and operator overrides", func(t *testing.T) {
		cacheRoot := filepath.Join(t.TempDir(), "gpu-cache")
		vars := map[string]string{
			homeEnvVar:             writableHome,
			neoCachePersistentVar:  "0",
			neoCacheDirVar:         "/custom/neo",
			clCacheDirVar:          "/custom/cl",
			mesaShaderCacheDirVar:  "/custom/mesa",
			mesaShaderCacheDisable: "true",
			cudaCachePathVar:       "/custom/cuda",
			cudaCacheMaxSizeVar:    "536870912",
		}
		env := ffmpegEnvironment{
			lookup:      func(k string) (string, bool) { v, ok := vars[k]; return v, ok },
			set:         func(k, v string) { vars[k] = v },
			unset:       func(k string) { delete(vars, k) },
			exists:      func(string) bool { return false },
			mkdirAll:    os.MkdirAll,
			writableDir: isWritableDir,
			gpuCacheDir: func() string { return cacheRoot },
			warned:      &sync.Map{},
		}

		var out bytes.Buffer
		prepareFFmpegEnvironment(slog.New(slog.NewTextHandler(&out, nil)), env)

		if _, hasXDG := vars[xdgCacheHomeVar]; hasXDG {
			t.Fatalf("XDG_CACHE_HOME = %q, want unset when HOME is writable", vars[xdgCacheHomeVar])
		}
		if vars[neoCacheDirVar] != "/custom/neo" || vars[clCacheDirVar] != "/custom/cl" ||
			vars[neoCachePersistentVar] != "0" || vars[mesaShaderCacheDirVar] != "/custom/mesa" ||
			vars[mesaShaderCacheDisable] != "true" || vars[cudaCachePathVar] != "/custom/cuda" ||
			vars[cudaCacheMaxSizeVar] != "536870912" {
			t.Fatalf("operator overrides were clobbered: %v", vars)
		}
	})

	t.Run("sets XDG_CACHE_HOME when HOME is unwritable and respects operator XDG_CACHE_HOME", func(t *testing.T) {
		cacheRoot := filepath.Join(t.TempDir(), "gpu-cache")
		vars := map[string]string{
			homeEnvVar:      "/unwritable/home",
			xdgCacheHomeVar: "/operator/xdg",
		}
		env := ffmpegEnvironment{
			lookup:      func(k string) (string, bool) { v, ok := vars[k]; return v, ok },
			set:         func(k, v string) { vars[k] = v },
			unset:       func(k string) { delete(vars, k) },
			exists:      func(string) bool { return false },
			mkdirAll:    os.MkdirAll,
			writableDir: func(string) bool { return false },
			gpuCacheDir: func() string { return cacheRoot },
			warned:      &sync.Map{},
		}
		prepareFFmpegEnvironment(slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), env)
		if vars[xdgCacheHomeVar] != "/operator/xdg" {
			t.Fatalf("operator XDG_CACHE_HOME overwritten: got %q", vars[xdgCacheHomeVar])
		}

		// Empty XDG_CACHE_HOME falls back to <dir>/xdg when writableDir returns false.
		vars[xdgCacheHomeVar] = ""
		prepareFFmpegEnvironment(slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), env)
		if vars[xdgCacheHomeVar] != filepath.Join(cacheRoot, "xdg") {
			t.Fatalf("XDG_CACHE_HOME = %q, want %q", vars[xdgCacheHomeVar], filepath.Join(cacheRoot, "xdg"))
		}
	})
}
