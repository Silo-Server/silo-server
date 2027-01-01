package playback

import (
	"bytes"
	"log/slog"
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
