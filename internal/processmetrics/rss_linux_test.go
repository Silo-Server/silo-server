package processmetrics

import (
	"bufio"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
)

func TestProcessMetricsLinuxChild(t *testing.T) {
	switch os.Getenv("SILO_PROCESS_METRICS_CHILD") {
	case "tiny":
		os.Exit(0)
	case "sync_allocate":
		mb, err := strconv.Atoi(os.Getenv("SILO_PROCESS_METRICS_ALLOC_MB"))
		if err != nil || mb <= 0 {
			mb = 64
		}
		// Signal parent that exec has completed, then wait for parent to
		// capture its start watermark (and optionally grow its own VmHWM)
		// before allocating and exiting.
		if _, err := os.Stdout.WriteString("ready\n"); err != nil {
			os.Exit(2)
		}
		buf := make([]byte, 1)
		_, _ = os.Stdin.Read(buf)
		memory := make([]byte, mb<<20)
		for i := 0; i < len(memory); i += 4096 {
			memory[i] = byte(i)
		}
		runtime.KeepAlive(memory)
		os.Exit(0)
	}
}

func rssSampleCount(t *testing.T, label string) uint64 {
	t.Helper()
	m := &dto.Metric{}
	if err := peakRSS.WithLabelValues(label).(interface{ Write(*dto.Metric) error }).Write(m); err != nil {
		t.Fatal(err)
	}
	return m.GetHistogram().GetSampleCount()
}

func TestFilterLinuxMaxRSSKiB(t *testing.T) {
	cases := []struct {
		name      string
		maxRSSKiB int64
		start     StartWatermark
		wantBytes float64
		wantOK    bool
	}{
		{
			name:      "omits when equal to parent watermark",
			maxRSSKiB: 100_000,
			start:     StartWatermark{captured: true, hwmKiB: 100_000, available: true},
			wantBytes: 0,
			wantOK:    false,
		},
		{
			name:      "omits when below parent watermark",
			maxRSSKiB: 99_999,
			start:     StartWatermark{captured: true, hwmKiB: 100_000, available: true},
			wantBytes: 0,
			wantOK:    false,
		},
		{
			name:      "records when above start watermark even if parent grows later",
			maxRSSKiB: 200_000,
			start:     StartWatermark{captured: true, hwmKiB: 100_000, available: true},
			wantBytes: 200_000 * 1024,
			wantOK:    true,
		},
		{
			name:      "omits when parent watermark is unavailable",
			maxRSSKiB: 200_000,
			start:     StartWatermark{captured: true, hwmKiB: 0, available: false},
			wantBytes: 0,
			wantOK:    false,
		},
		{
			name:      "omits non-positive maxRSS",
			maxRSSKiB: 0,
			start:     StartWatermark{captured: true, hwmKiB: 100_000, available: true},
			wantBytes: 0,
			wantOK:    false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := filterLinuxMaxRSSKiB(tc.maxRSSKiB, tc.start)
			if ok != tc.wantOK || got != tc.wantBytes {
				t.Fatalf("filterLinuxMaxRSSKiB(%d, %+v) = (%.0f, %v), want (%.0f, %v)", tc.maxRSSKiB, tc.start, got, ok, tc.wantBytes, tc.wantOK)
			}
		})
	}
}

func TestLinuxOmitsInheritedParentHighWaterMark(t *testing.T) {
	if _, ok := selfPeakRSSKiB(); !ok {
		t.Skip("/proc/self/status VmHWM unavailable (missing procfs)")
	}

	// Raise this parent process's VmHWM well above a tiny child's own footprint.
	parentBuf := make([]byte, 64<<20)
	for i := 0; i < len(parentBuf); i += 4096 {
		parentBuf[i] = byte(i)
	}
	runtime.KeepAlive(parentBuf)

	beforeExits := testutil.ToFloat64(exits.WithLabelValues("analysis", "success"))
	beforeRSS := rssSampleCount(t, "analysis")

	cmd := exec.Command(os.Args[0], "-test.run=^TestProcessMetricsLinuxChild$")
	cmd.Env = append(os.Environ(), "SILO_PROCESS_METRICS_CHILD=tiny")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	startWatermark := CaptureStartWatermark()
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	RecordWithStartWatermark(Analysis, cmd.ProcessState, nil, nil, startWatermark)

	if got := testutil.ToFloat64(exits.WithLabelValues("analysis", "success")); got != beforeExits+1 {
		t.Fatalf("expected exit count %v, got %v", beforeExits+1, got)
	}
	if got := rssSampleCount(t, "analysis"); got != beforeRSS {
		rss, _ := maximumRSSWithStart(cmd.ProcessState, startWatermark)
		t.Fatalf("expected tiny child peak RSS to be omitted when <= parent VmHWM, got sample count %d (before %d), maximumRSS=%.0f", got, beforeRSS, rss)
	}
}

func TestLinuxRecordsChildExceedingStartWatermarkDespiteLaterParentGrowth(t *testing.T) {
	baseHWMKiB, ok := selfPeakRSSKiB()
	if !ok {
		t.Skip("/proc/self/status VmHWM unavailable (missing procfs)")
	}
	// Child will allocate 48 MiB above the start watermark; parent will later
	// grow by 96 MiB after Start so a Wait-time watermark would falsely omit it.
	allocMB := int(baseHWMKiB/1024) + 48

	beforeExits := testutil.ToFloat64(exits.WithLabelValues("probe", "success"))
	beforeRSS := rssSampleCount(t, "probe")

	cmd := exec.Command(os.Args[0], "-test.run=^TestProcessMetricsLinuxChild$")
	cmd.Env = append(
		os.Environ(),
		"SILO_PROCESS_METRICS_CHILD=sync_allocate",
		"SILO_PROCESS_METRICS_ALLOC_MB="+strconv.Itoa(allocMB),
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	startWatermark := CaptureStartWatermark()

	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || line != "ready\n" {
		_ = stdin.Close()
		_ = cmd.Wait()
		t.Fatalf("child readiness: %q %v", line, err)
	}

	// Grow parent VmHWM well above the child's target allocation while child runs.
	laterParentBuf := make([]byte, 96<<20)
	for i := 0; i < len(laterParentBuf); i += 4096 {
		laterParentBuf[i] = byte(i)
	}
	runtime.KeepAlive(laterParentBuf)

	_ = stdin.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	RecordWithStartWatermark(Probe, cmd.ProcessState, nil, nil, startWatermark)

	if got := testutil.ToFloat64(exits.WithLabelValues("probe", "success")); got != beforeExits+1 {
		t.Fatalf("expected exit count %v, got %v", beforeExits+1, got)
	}
	rss, ok := maximumRSSWithStart(cmd.ProcessState, startWatermark)
	if !ok || rss <= float64(startWatermark.hwmKiB)*1024 {
		t.Fatalf("expected child peak RSS > start watermark (%d KiB), got rss=%.0f ok=%v", startWatermark.hwmKiB, rss, ok)
	}
	if got := rssSampleCount(t, "probe"); got != beforeRSS+1 {
		t.Fatalf("expected peak RSS sample count %d, got %d", beforeRSS+1, got)
	}
}

func TestParseProcStatusVmHWMKiB(t *testing.T) {
	cases := []struct {
		name   string
		input  string
		want   int64
		wantOK bool
	}{
		{
			name:   "standard proc status",
			input:  "Name:\tsilo\nVmPeak:\t 123456 kB\nVmHWM:\t  993940 kB\nVmRSS:\t  346964 kB\n",
			want:   993940,
			wantOK: true,
		},
		{
			name:   "missing VmHWM",
			input:  "Name:\tsilo\nVmRSS:\t  346964 kB\n",
			want:   0,
			wantOK: false,
		},
		{
			name:   "zero value",
			input:  "VmHWM:\t0 kB\n",
			want:   0,
			wantOK: false,
		},
		{
			name:   "non-kB unit",
			input:  "VmHWM:\t993940 MB\n",
			want:   0,
			wantOK: false,
		},
		{
			name:   "malformed number",
			input:  "VmHWM:\tabc kB\n",
			want:   0,
			wantOK: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseProcStatusVmHWMKiB([]byte(tc.input))
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("parseProcStatusVmHWMKiB() = (%d, %v), want (%d, %v)", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}
