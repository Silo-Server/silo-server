package processmetrics

import (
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
	case "allocate":
		mb, err := strconv.Atoi(os.Getenv("SILO_PROCESS_METRICS_ALLOC_MB"))
		if err != nil || mb <= 0 {
			mb = 64
		}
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

func TestLinuxOmitsInheritedParentHighWaterMark(t *testing.T) {
	// Raise this parent process's VmHWM well above a tiny child's own footprint.
	parentBuf := make([]byte, 128<<20)
	for i := 0; i < len(parentBuf); i += 4096 {
		parentBuf[i] = byte(i)
	}
	runtime.KeepAlive(parentBuf)

	beforeExits := testutil.ToFloat64(exits.WithLabelValues("analysis", "success"))
	beforeRSS := rssSampleCount(t, "analysis")

	cmd := exec.Command(os.Args[0], "-test.run=^TestProcessMetricsLinuxChild$")
	cmd.Env = append(os.Environ(), "SILO_PROCESS_METRICS_CHILD=tiny")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	Record(Analysis, cmd.ProcessState, nil, nil)

	if got := testutil.ToFloat64(exits.WithLabelValues("analysis", "success")); got != beforeExits+1 {
		t.Fatalf("expected exit count %v, got %v", beforeExits+1, got)
	}
	if got := rssSampleCount(t, "analysis"); got != beforeRSS {
		rss, _ := maximumRSS(cmd.ProcessState)
		t.Fatalf("expected tiny child peak RSS to be omitted when <= parent VmHWM, got sample count %d (before %d), maximumRSS=%.0f", got, beforeRSS, rss)
	}
}

func TestLinuxRecordsChildExceedingParentHighWaterMark(t *testing.T) {
	parentHWMKiB, ok := selfPeakRSSKiB()
	if !ok || parentHWMKiB <= 0 {
		t.Fatalf("expected readable /proc/self/status VmHWM, got %d ok=%v", parentHWMKiB, ok)
	}
	allocMB := int(parentHWMKiB/1024) + 64

	beforeExits := testutil.ToFloat64(exits.WithLabelValues("probe", "success"))
	beforeRSS := rssSampleCount(t, "probe")

	cmd := exec.Command(os.Args[0], "-test.run=^TestProcessMetricsLinuxChild$")
	cmd.Env = append(
		os.Environ(),
		"SILO_PROCESS_METRICS_CHILD=allocate",
		"SILO_PROCESS_METRICS_ALLOC_MB="+strconv.Itoa(allocMB),
	)
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	Record(Probe, cmd.ProcessState, nil, nil)

	if got := testutil.ToFloat64(exits.WithLabelValues("probe", "success")); got != beforeExits+1 {
		t.Fatalf("expected exit count %v, got %v", beforeExits+1, got)
	}
	rss, ok := maximumRSS(cmd.ProcessState)
	if !ok || rss <= float64(parentHWMKiB)*1024 {
		t.Fatalf("expected child peak RSS > parent VmHWM (%d KiB), got rss=%.0f ok=%v", parentHWMKiB, rss, ok)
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
