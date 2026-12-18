package playback

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/playback/keyframes"
	"github.com/Silo-Server/silo-server/internal/processmetrics"
)

func TestCopyGroupAssemblerFinishesBeforeProcessDone(t *testing.T) {
	dir := t.TempDir()
	plan := &copySegmentPlan{durations: []float64{2}, keyframes: []float64{0}, firstKey: []int{0}}
	a := newCopyGroupAssembler(dir, plan)
	prefix := a.startRun(0, "copy", 0)
	if err := os.WriteFile(filepath.Join(dir, "init.mp4"), testInit(), 0o600); err != nil {
		t.Fatal(err)
	}
	group := box("moof", box("traf", fullBox("tfhd", 0, 0x20000, u32(1)), fullBox("tfdt", 1, 0, u64(0))))
	if err := os.WriteFile(filepath.Join(dir, prefix+"000000.m4s"), group, 0o600); err != nil {
		t.Fatal(err)
	}
	s := &TranscodeSession{outputDir: dir, opts: plannedOpts(), copyPlan: plan, copyGroups: a, running: true, done: make(chan struct{})}
	cmd := exec.CommandContext(t.Context(), "true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Delay assembly until the process is reaped. Public completion must still
	// wait for its final group to become a segment.
	a.mu.Lock()
	exited := make(chan struct{})
	go s.monitorFFmpeg(t.Context(), cmd, s.done, func() { close(exited) }, s.opts, nil, time.Now(), processmetrics.StartWatermark{})
	<-exited
	a.mu.Unlock()
	select {
	case <-s.done:
	case <-time.After(5 * time.Second):
		t.Fatal("assembly did not finish")
	}
	lease, err := s.WaitForOpenSegment(plannedSegmentName(0), time.Second)
	if err != nil {
		t.Fatalf("completed process left its final segment unavailable: %v", err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	if s.IsRunning() {
		t.Fatal("completed process still reported running")
	}
}

// A run whose FFmpeg was stopped to replace it doesn't join the groups it
// copied ahead before reporting done: on fast storage FFmpeg runs hundreds of
// segments ahead of the assembler, and the restart waits on done.
func TestCopyGroupAssemblerLeavesAStoppedRunsBacklog(t *testing.T) {
	dir := t.TempDir()
	plan := &copySegmentPlan{durations: []float64{2, 2, 2}, keyframes: []float64{0, 2, 4}, firstKey: []int{0, 1, 2}}
	a := newCopyGroupAssembler(dir, plan)
	prefix := a.startRun(0, "copy", 0)
	if err := os.WriteFile(filepath.Join(dir, "init.mp4"), testInit(), 0o600); err != nil {
		t.Fatal(err)
	}
	writeGroup := func(k int) {
		group := box("moof", box("traf", fullBox("tfhd", 0, 0x20000, u32(1)), fullBox("tfdt", 1, 0, u64(uint64(k*2*12800)))))
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%s%06d.m4s", prefix, k)), group, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeGroup(0)
	writeGroup(1)
	if err := a.scan(false); err != nil {
		t.Fatal(err)
	}
	if !a.hasSegment(0) {
		t.Fatal("segment 0 not assembled before the restart")
	}
	writeGroup(2)

	ctx, cancel := context.WithCancel(t.Context())
	s := &TranscodeSession{outputDir: dir, opts: plannedOpts(), copyPlan: plan, copyGroups: a, running: true, done: make(chan struct{})}
	cmd := exec.CommandContext(ctx, "sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Hold assembly until FFmpeg is stopped, as a restart stops it.
	a.mu.Lock()
	exited := make(chan struct{})
	go s.monitorFFmpeg(ctx, cmd, s.done, func() { close(exited) }, s.opts, nil, time.Now(), processmetrics.StartWatermark{})
	cancel()
	<-exited
	a.mu.Unlock()
	select {
	case <-s.done:
	case <-time.After(5 * time.Second):
		t.Fatal("stopped run did not finish")
	}
	if a.hasSegment(2) {
		t.Fatal("the stopped run joined the group it copied ahead before reporting done")
	}
}

func TestCopyGroupAssemblerStopsFFmpegWhenARunBreaks(t *testing.T) {
	dir := t.TempDir()
	plan := &copySegmentPlan{durations: []float64{2, 2}, keyframes: []float64{0, 2}, firstKey: []int{0, 1}}
	a := newCopyGroupAssembler(dir, plan)
	prefix := a.startRun(0, "copy", 0)
	if err := os.WriteFile(filepath.Join(dir, "init.mp4"), testInit(), 0o600); err != nil {
		t.Fatal(err)
	}
	// The second group starts at 0.5s, where the plan has no keyframe.
	group := func(decode uint64) []byte {
		return box("moof", box("traf", fullBox("tfhd", 0, 0x20000, u32(1)), fullBox("tfdt", 1, 0, u64(decode))))
	}
	for n, decode := range []uint64{0, 6400} {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%s%06d.m4s", prefix, n)), group(decode), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := exec.CommandContext(ctx, "sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	s := &TranscodeSession{outputDir: dir, opts: plannedOpts(), copyPlan: plan, copyGroups: a, running: true,
		done: make(chan struct{}), cancel: cancel}
	go s.monitorFFmpeg(ctx, cmd, s.done, func() {}, s.opts, nil, time.Now(), processmetrics.StartWatermark{})
	select {
	case <-s.done:
	case <-time.After(10 * time.Second):
		t.Fatal("FFmpeg kept running after its run stopped assembling")
	}
	if err := s.WaitError(); err == nil || !strings.Contains(err.Error(), "place keyframe group") {
		t.Fatalf("wait error = %v, want the assembly failure", err)
	}
}

// Groups that don't fall on the plan's keyframes show its Cues are wrong for
// the file, so the run stops and later playbacks of the file keep FFmpeg's
// playlist.
func TestCopyGroupAssemblerRejectsTheFileWhenGroupsMismatchThePlan(t *testing.T) {
	for name, tc := range map[string]struct {
		groups []float64
		reject bool
	}{
		"matches": {groups: []float64{0, 2, 4}},
		// FFmpeg cut at a keyframe the Cues left out.
		"group between keyframes": {groups: []float64{0, 2, 3}, reject: true},
		// The Cues list a keyframe FFmpeg didn't cut at.
		"skipped keyframe": {groups: []float64{0, 2, 6}, reject: true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			a, prefix, rejected := rejectableRun(t, dir)
			for n, at := range tc.groups {
				group := box("moof", box("traf", fullBox("tfhd", 0, 0x20000, u32(1)), fullBox("tfdt", 1, 0, u64(uint64(at*12800)))))
				if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%s%06d.m4s", prefix, n)), group, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			err := a.scan(false)
			if rejected() != tc.reject || (err != nil) != tc.reject {
				t.Fatalf("scan err %v, rejected %v; want rejected %v", err, rejected(), tc.reject)
			}
		})
	}
}

// A group too large to assemble in memory stops the run, and later playbacks
// of the file aren't planned. Its keyframe index is right, so it isn't
// rejected: the HEVC IDR primer still reads it.
func TestCopyGroupAssemblerStopsPlanningAFileWhenAGroupIsTooLarge(t *testing.T) {
	dir := t.TempDir()
	a, prefix, rejected := rejectableRun(t, dir)
	stubKeyframeIndex(t, keyframes.Index{Keyframes: a.plan.keyframes, VideoEnd: 8, File: a.plan.file}, nil)
	if planOrNil(t, plannedOpts()) == nil {
		t.Fatal("the file wasn't planned before its group was too large")
	}
	// Sparse: the scan stats it and never reads it.
	group, err := os.Create(filepath.Join(dir, prefix+"000000.m4s"))
	if err != nil {
		t.Fatal(err)
	}
	if err := group.Truncate(maxPlannedSegmentBytes + 1); err != nil {
		t.Fatal(err)
	}
	if err := group.Close(); err != nil {
		t.Fatal(err)
	}
	if err := a.scan(false); !errors.Is(err, errPlannedSegmentTooLarge) {
		t.Fatalf("scan err %v; want errPlannedSegmentTooLarge", err)
	}
	if rejected() {
		t.Error("the file's keyframe index was rejected")
	}
	if planOrNil(t, plannedOpts()) != nil {
		t.Error("the file was planned again")
	}
}

// rejectableRun starts a run of a four-segment fMP4 plan whose file version
// Reject can mark, and reports whether it was.
func rejectableRun(t *testing.T, dir string) (a *copyGroupAssembler, prefix string, rejected func() bool) {
	t.Helper()
	// Not Matroska: Load reports ErrNoIndex, and ErrIncompleteIndex only once
	// the file is rejected.
	source := filepath.Join(dir, "source.mkv")
	if err := os.WriteFile(source, []byte("not matroska"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(source)
	if err != nil {
		t.Fatal(err)
	}
	plan := &copySegmentPlan{durations: []float64{2, 2, 2, 2}, keyframes: []float64{0, 2, 4, 6}, firstKey: []int{0, 1, 2, 3},
		file: keyframes.Version{Path: source, Size: info.Size(), ModTime: info.ModTime()}}
	a = newCopyGroupAssembler(dir, plan)
	prefix = a.startRun(0, "copy", 0)
	if err := os.WriteFile(filepath.Join(dir, "init.mp4"), testInit(), 0o600); err != nil {
		t.Fatal(err)
	}
	return a, prefix, func() bool {
		_, err := keyframes.Load(t.Context(), source)
		return errors.Is(err, keyframes.ErrIncompleteIndex)
	}
}

// Enforce the budget while the segment is still incomplete. The sparse
// files stand in for groups whose timestamps the reader has already read.
func TestCopyGroupBudgetBeforeSegmentCompletes(t *testing.T) {
	dir := t.TempDir()
	plan := &copySegmentPlan{mpegts: true, durations: []float64{2, 2}, keyframes: []float64{0, 2, 2.5, 3}, firstKey: []int{0, 1}}
	a := newCopyGroupAssembler(dir, plan)
	a.startRun(0, "copy", 0)
	for i, size := range []int64{maxPlannedSegmentBytes, maxPlannedSegmentBytes - 1, 2} {
		path := filepath.Join(dir, fmt.Sprintf("group%d.ts", i))
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(path, size); err != nil {
			t.Fatal(err)
		}
		err := a.placeLocked(a.run, path, plan.keyframes[i])
		if i < 2 && err != nil {
			t.Fatalf("group %d within its own segment budget: %v", i, err)
		}
		if i == 2 && !errors.Is(err, errPlannedSegmentTooLarge) {
			t.Fatalf("incomplete segment over budget: got %v, want errPlannedSegmentTooLarge", err)
		}
	}
}
