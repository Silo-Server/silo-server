package nodemetrics

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// fakeClock advances only when a test says so, so every rate in this package is
// computed against an interval the test chose rather than against however long
// the test machine happened to take.
type fakeClock struct{ at time.Time }

func newFakeClock() *fakeClock {
	return &fakeClock{at: time.Date(2026, 8, 26, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) now() time.Time { return c.at }

func (c *fakeClock) advance(d time.Duration) { c.at = c.at.Add(d) }

// procTree builds a fake /proc under t.TempDir and returns its path.
type procTree struct {
	t    *testing.T
	root string
}

func newProcTree(t *testing.T) *procTree {
	t.Helper()
	return &procTree{t: t, root: t.TempDir()}
}

// write creates a file relative to the tree root, making parents as needed.
func (p *procTree) write(relPath, content string) {
	p.t.Helper()
	full := filepath.Join(p.root, relPath)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		p.t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		p.t.Fatalf("write %s: %v", full, err)
	}
}

// writeIdleHost lays down an idle one-core /proc/stat, an idle loadavg, 1 MiB
// of memory and no network interfaces.
func (p *procTree) writeIdleHost() {
	p.t.Helper()
	p.write("stat", "cpu  0 0 0 0 0 0 0 0\n")
	p.write("loadavg", "0 0 0 0/0 0\n")
	p.write("meminfo", "MemTotal: 1024 kB\n")
	p.write("net/dev", "")
}

// newTestSampler wires a sampler onto a fake /proc with a fake clock and no
// real subprocess, statfs or hardware access.
func newTestSampler(t *testing.T, tree *procTree, clock *fakeClock, opts Options) *Sampler {
	t.Helper()
	if opts.Now == nil {
		opts.Now = clock.now
	}
	if opts.FFmpegChildren == nil {
		opts.FFmpegChildren = func() []int { return nil }
	}
	s := NewSampler(opts)
	s.goos = "linux"
	s.procDir = tree.root
	s.dxgPath = filepath.Join(tree.root, "dxg")
	// Point hostProcDir at a path that does not exist by default so tests are
	// deterministic regardless of whether the machine running them happens to
	// have a real /host/proc; tests that exercise the lxcfs override set this
	// explicitly to a tree that does.
	s.hostProcDir = filepath.Join(tree.root, "no-such-host-proc")
	// Every cgroup source is cleared, not just the ones a given test sets: these
	// default to real host paths, and on Linux a test that forgot one reads the
	// machine it is running on instead of its fixture.
	s.cgroupUsagePaths = nil
	s.cgroupCPUPaths = nil
	s.cgroupCPUSetPaths = nil
	s.statfs = func(string) (fsStats, error) { return fsStats{}, os.ErrNotExist }
	s.runNVIDIASMI = func(context.Context) ([]byte, error) { return nil, os.ErrNotExist }
	return s
}

// The exact JSON is a wire contract: node health responses, the admin resources
// endpoint, and the persisted last_stats column all carry this shape.
func TestSnapshotJSONShape(t *testing.T) {
	total := 71
	video, render := 63, 12
	vramUsed := int64(812)
	vramTotal := int64(8192)
	snapshot := Snapshot{
		Available: true,
		System: &SystemStats{
			CPUPct:     41,
			Load1:      3.2,
			Cores:      16,
			MemUsedMB:  9011,
			MemTotalMB: 32768,
			Disks: []DiskStats{
				{Path: "/transcode", UsedGB: 210, TotalGB: 500},
				{Path: "/media", UsedGB: 7100, TotalGB: 8000, Stale: true},
				{Path: "/gone", Unavailable: true},
			},
			NetRxBps: 1200000,
			NetTxBps: 98000000,
		},
		GPU: []GPUStats{{
			Device:        "/dev/dri/renderD128",
			Vendor:        "intel",
			Sessions:      2,
			VideoBusyPct:  &video,
			RenderBusyPct: &render,
			TotalBusyPct:  &total,
			VRAMUsedMB:    &vramUsed,
			VRAMTotalMB:   &vramTotal,
			Source:        SourceFdinfoNVIDIASMI,
		}},
	}

	encoded, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}

	system, ok := decoded["system"].(map[string]any)
	if !ok {
		t.Fatalf("system missing from %s", encoded)
	}
	for _, key := range []string{"cpu_pct", "load1", "cores", "mem_used_mb", "mem_total_mb", "disks", "net_rx_bps", "net_tx_bps"} {
		if _, ok := system[key]; !ok {
			t.Fatalf("system.%s missing from %s", key, encoded)
		}
	}
	disks := system["disks"].([]any)
	if _, ok := disks[0].(map[string]any)["stale"]; ok {
		t.Fatalf("stale emitted for a fresh disk: %s", encoded)
	}
	if stale, _ := disks[1].(map[string]any)["stale"].(bool); !stale {
		t.Fatalf("stale missing for a stale disk: %s", encoded)
	}
	if unavailable, _ := disks[2].(map[string]any)["unavailable"].(bool); !unavailable {
		t.Fatalf("unavailable missing: %s", encoded)
	}

	gpu := decoded["gpu"].([]any)[0].(map[string]any)
	for _, key := range []string{"device", "vendor", "sessions", "video_busy_pct", "render_busy_pct", "total_busy_pct", "vram_used_mb", "vram_total_mb", "source"} {
		if _, ok := gpu[key]; !ok {
			t.Fatalf("gpu.%s missing from %s", key, encoded)
		}
	}

	// Absent enrichment must be absent, not zero: an operator reading
	// total_busy_pct: 0 would conclude the GPU is idle when nothing measured it.
	bare, err := json.Marshal(Snapshot{Available: true, GPU: []GPUStats{{Device: "/dev/dri/renderD128", Source: SourceFdinfo}}})
	if err != nil {
		t.Fatal(err)
	}
	var bareDecoded map[string]any
	if err := json.Unmarshal(bare, &bareDecoded); err != nil {
		t.Fatal(err)
	}
	if _, ok := bareDecoded["system"]; ok {
		t.Fatalf("system emitted when absent: %s", bare)
	}
	bareGPU := bareDecoded["gpu"].([]any)[0].(map[string]any)
	for _, key := range []string{"video_busy_pct", "render_busy_pct", "total_busy_pct", "vram_used_mb", "vram_total_mb", "vendor"} {
		if _, ok := bareGPU[key]; ok {
			t.Fatalf("gpu.%s emitted when absent: %s", key, bare)
		}
	}
}
