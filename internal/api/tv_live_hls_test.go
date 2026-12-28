package api

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/livetv/hls"
)

// TestMain points the live packaging part's scratch root into a directory of
// the test binary's own. A router a test starts starts that part, which makes
// its root at once; without this it would be the production default at
// /tmp/silo-transcode/.livetv, shared by everyone on the host.
func TestMain(m *testing.M) {
	if os.Getenv(hls.ScratchDirEnv) != "" {
		os.Exit(m.Run())
	}
	dir, err := os.MkdirTemp("", "silo-api-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	_ = os.Setenv(hls.ScratchDirEnv, filepath.Join(dir, "livetv-scratch"))
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// Two cores in one process (tests make them): the end of one's
// application context closes its packaging and leaves the other's running.
func TestTwoCoresKeepTheirOwnPackaging(t *testing.T) {
	root := filepath.Join(t.TempDir(), "scratch")
	t.Setenv(hls.ScratchDirEnv, root)
	deps := Dependencies{Config: &config.Config{}}
	start := func() func() {
		core := &liveTV{}
		if err := buildLiveTVHLS(deps, core); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		if err := startLiveTVHLS(ctx, core); err != nil {
			t.Fatal(err)
		}
		return func() {
			cancel()
			if err := closeLiveTVHLS(t.Context(), core); err != nil {
				t.Fatal(err)
			}
		}
	}
	instanceDirs := func() int {
		entries, _ := os.ReadDir(root)
		n := 0
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "i-") {
				n++
			}
		}
		return n
	}
	endOne := start()
	endTwo := start()
	if n := instanceDirs(); n != 2 {
		t.Fatalf("%d instance directories, want 2", n)
	}
	endOne()
	if n := instanceDirs(); n != 1 {
		t.Fatalf("%d instance directories after the first core ended, want 1", n)
	}
	endTwo()
	if n := instanceDirs(); n != 0 {
		t.Fatalf("%d instance directories left", n)
	}
}
