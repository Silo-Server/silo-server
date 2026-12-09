package playback

import (
	"context"
	"io"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

func remuxCompletedCount(t *testing.T) float64 {
	return remuxOutcomeCount(t, "")
}

func remuxOutcomeCount(t *testing.T, outcome string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var total float64
	for _, family := range families {
		if family.GetName() != "silo_subprocess_exits_total" {
			continue
		}
		for _, metric := range family.Metric {
			matchesOutcome := outcome == ""
			for _, label := range metric.Label {
				if label.GetName() == "outcome" && label.GetValue() == outcome {
					matchesOutcome = true
				}
			}
			if !matchesOutcome {
				continue
			}
			for _, label := range metric.Label {
				if label.GetName() == "workload" && label.GetValue() == "remux" {
					total += metric.GetCounter().GetValue()
				}
			}
		}
	}
	return total
}

// startDrainedRemuxSession runs script as the remux child and reads its
// output to EOF, leaving the session for the test to close.
func startDrainedRemuxSession(t *testing.T, script string) (*RemuxSession, *exec.Cmd) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", script)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	session := &RemuxSession{cmd: cmd, ctx: ctx, cancel: cancel, outputPipe: stdout}
	if _, err := io.Copy(io.Discard, session); err != nil {
		t.Fatal(err)
	}
	return session, cmd
}

func TestRemuxCleanupPreservesCompletedFailureOutcome(t *testing.T) {
	session, cmd := startDrainedRemuxSession(t, "printf failed; exit 7")
	before := remuxOutcomeCount(t, "error")
	if err := session.Close(); err == nil {
		t.Fatal("expected child failure")
	}
	if cmd.ProcessState.ExitCode() != 7 {
		t.Fatalf("child exit: %v", cmd.ProcessState)
	}
	if got := remuxOutcomeCount(t, "error"); got != before+1 {
		t.Fatalf("cleanup hid completed error: count=%v", got-before)
	}
}

func TestRemuxRepeatedCloseReapsAndAccountsOnce(t *testing.T) {
	session, cmd := startDrainedRemuxSession(t, "printf complete")
	before := remuxCompletedCount(t)
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() { _ = session.Close() })
	}
	wg.Wait()
	if got := remuxCompletedCount(t); got != before+1 {
		t.Fatalf("one process counted %v completions", got-before)
	}
	if cmd.ProcessState == nil {
		t.Fatal("child was not reaped")
	}
}

// exportedLabelSets returns the label sets the default registry exports for a
// metric family, each as "name=value" pairs sorted and joined by commas.
func exportedLabelSets(t *testing.T, family string) map[string]bool {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	sets := map[string]bool{}
	for _, f := range families {
		if f.GetName() != family {
			continue
		}
		for _, metric := range f.Metric {
			pairs := make([]string, 0, len(metric.Label))
			for _, label := range metric.Label {
				pairs = append(pairs, label.GetName()+"="+label.GetValue())
			}
			sort.Strings(pairs)
			sets[strings.Join(pairs, ",")] = true
		}
	}
	return sets
}

// Every label set a route event can produce is exported from the API's start,
// so rate() and increase() count the first observation after a restart (#5888).
func TestInitRouteEventMetricsExportsEveryLabelSet(t *testing.T) {
	InitRouteEventMetrics()
	clients := []string{"none", "web", "apple", "android", "other"}
	deliveries := []string{"original_http", "server_remux_progressive", "server_remux_hls", "server_transcode_hls", "unknown"}
	modes := []string{"never", "ask", "always"}
	actions := []string{"none", "ignored", "lowered", "restored", "accepted", "kept", "timed_out", "cant_lower"}

	want := map[string]map[string]bool{
		"silo_playback_first_frame_seconds":     {},
		"silo_playback_stall_ratio":             {},
		"silo_playback_buffering_actions_total": {},
	}
	for _, client := range clients {
		want["silo_playback_first_frame_seconds"]["client="+client] = true
		for _, delivery := range deliveries {
			want["silo_playback_stall_ratio"]["client="+client+",delivery="+delivery] = true
		}
	}
	for _, mode := range modes {
		for _, action := range actions {
			want["silo_playback_buffering_actions_total"]["action="+action+",mode="+mode] = true
		}
	}

	for family, wantSets := range want {
		got := exportedLabelSets(t, family)
		for set := range wantSets {
			if !got[set] {
				t.Errorf("%s{%s} is not exported", family, set)
			}
		}
		for set := range got {
			if !wantSets[set] {
				t.Errorf("%s{%s} is exported but is not a label set a route event can produce", family, set)
			}
		}
	}
}
