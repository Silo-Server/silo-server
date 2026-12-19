package processmetrics

import (
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
)

func TestProcessMetricsLinuxChild(t *testing.T) {
	if os.Getenv("SILO_PROCESS_METRICS_CHILD") == "tiny" {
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

	// Bounded 64 MiB parent allocation raises VmHWM well above a tiny child.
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

func TestLinuxStartWatermarkPreservesChildWhenParentGrowsLater(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestProcessMetricsLinuxChild$")
	cmd.Env = append(os.Environ(), "SILO_PROCESS_METRICS_CHILD=tiny")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	usage, ok := cmd.ProcessState.SysUsage().(*syscall.Rusage)
	if !ok || usage.Maxrss <= 1 {
		t.Fatalf("unexpected child rusage: %+v ok=%v", usage, ok)
	}
	childKiB := int64(usage.Maxrss) //nolint:unconvert // syscall.Rusage.Maxrss is int32 on 32-bit Linux (arm/386)
	startKiB := childKiB - 1
	laterParentKiB := childKiB + 4096

	origReader := readSelfPeakRSSKiB
	t.Cleanup(func() { readSelfPeakRSSKiB = origReader })

	// Capture watermark at Start (startKiB < childKiB).
	readSelfPeakRSSKiB = func() (int64, bool) { return startKiB, true }
	startWatermark := CaptureStartWatermark()

	// Parent VmHWM grows above the child before completion (childKiB <= laterParentKiB).
	readSelfPeakRSSKiB = func() (int64, bool) { return laterParentKiB, true }

	// Completion-time sampling (Record) would suppress this child.
	beforeCompletionRSS := rssSampleCount(t, "probe")
	Record(Probe, cmd.ProcessState, nil, nil)
	if got := rssSampleCount(t, "probe"); got != beforeCompletionRSS {
		t.Fatalf("expected completion-time sampling to omit child when childKiB (%d) <= laterParentKiB (%d), got sample count %d (before %d)", childKiB, laterParentKiB, got, beforeCompletionRSS)
	}

	// Start-time watermark preserves the measurable child peak.
	beforeStartRSS := rssSampleCount(t, "probe")
	beforeExits := testutil.ToFloat64(exits.WithLabelValues("probe", "success"))
	RecordWithStartWatermark(Probe, cmd.ProcessState, nil, nil, startWatermark)
	if got := testutil.ToFloat64(exits.WithLabelValues("probe", "success")); got != beforeExits+1 {
		t.Fatalf("expected exit count %v, got %v", beforeExits+1, got)
	}
	if got := rssSampleCount(t, "probe"); got != beforeStartRSS+1 {
		t.Fatalf("expected start-time watermark to record child when startKiB (%d) < childKiB (%d) <= laterParentKiB (%d), got sample count %d (before %d)", startKiB, childKiB, laterParentKiB, got, beforeStartRSS)
	}
	rss, ok := maximumRSSWithStart(cmd.ProcessState, startWatermark)
	if !ok || rss != float64(childKiB)*1024 {
		t.Fatalf("maximumRSSWithStart() = (%.0f, %v), want (%.0f, true)", rss, ok, float64(childKiB)*1024)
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
