package playback

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/playback/keyframes"
)

func TestCopyGroupAssemblerFinishesBeforeProcessDone(t *testing.T) {
	dir := t.TempDir()
	plan := &copySegmentPlan{durations: []float64{2}, keyframes: []float64{0}, firstKey: []int{0}}
	a := newCopyGroupAssembler(dir, plan)
	prefix := a.startRun(0, "copy", 0)
	if err := os.WriteFile(filepath.Join(dir, "init.mp4"), testInit(), 0o600); err != nil {
		t.Fatal(err)
	}
	writeCopyGroups(t, dir, prefix, 1)
	s := &TranscodeSession{outputDir: dir, opts: plannedOpts(), copyPlan: plan, copyGroups: a, running: true, done: make(chan struct{})}
	cmd := exec.CommandContext(t.Context(), "true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Delay assembly until the process is reaped. Public completion must still
	// wait for its final group to become a segment.
	a.mu.Lock()
	exited := make(chan struct{})
	go s.monitorFFmpeg(t.Context(), cmd, s.done, func() { close(exited) }, s.opts, nil, time.Now())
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

// Pause on a group after the two that anchor the run. A backlog on fast
// storage must not keep the first complete segment from the player.
type pausedGroupReader struct {
	copyGroupReader
	reading, resume chan struct{}
}

func (r pausedGroupReader) start(data []byte) (float64, error) {
	at, err := r.copyGroupReader.start(data)
	if at == 4 {
		close(r.reading)
		<-r.resume
	}
	return at, err
}

func TestCopyGroupAssemblerPublishesBeforeReadingAhead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		a, prefix, _ := rejectableRun(t, dir)
		writeCopyGroups(t, dir, prefix, 3)
		paused := pausedGroupReader{a.run.reader, make(chan struct{}), make(chan struct{})}
		a.run.reader = paused
		s := &TranscodeSession{outputDir: dir, opts: plannedOpts(), copyPlan: a.plan, copyGroups: a, running: true}
		ready := make(chan error, 1)
		go func() {
			_, err := s.WaitForGenerationManifestContext(t.Context(), time.Second)
			ready <- err
		}()
		synctest.Wait()
		done := make(chan error, 1)
		go func() { done <- a.scan(t.Context(), "", false) }()
		select {
		case err := <-done:
			t.Fatalf("scan ended before the third group: %v", err)
		case <-paused.reading:
		}
		defer func() {
			close(paused.resume)
			if err := <-done; err != nil {
				t.Error(err)
			}
		}()
		lease, err := s.OpenSegment(plannedSegmentName(0))
		if err != nil {
			t.Fatalf("first segment still unavailable during read ahead: %v", err)
		}
		if err := lease.Close(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		select {
		case err := <-ready:
			if err != nil {
				t.Fatalf("first segment available but manifest not ready: %v", err)
			}
		default:
			t.Fatal("the first segment did not wake the manifest request")
		}
	})
}

// FFmpeg exited after one group, so only the final scan can anchor it. A
// missing group at that point must fail assembly without panicking.
func TestCopyGroupAssemblerLosesPendingGroup(t *testing.T) {
	dir := t.TempDir()
	a, prefix, _ := rejectableRun(t, dir)
	writeCopyGroups(t, dir, prefix, 1)
	path := filepath.Join(dir, prefix+"000000.m4s")
	if err := a.scan(t.Context(), "", false); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := a.scan(t.Context(), "", true); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lost pending group: got %v, want file not found", err)
	}
}

func writeCopyGroups(t *testing.T, dir, prefix string, count int) {
	t.Helper()
	for n := range count {
		writeCopyGroup(t, dir, prefix, n, float64(n*2))
	}
}

func writeCopyGroup(t *testing.T, dir, prefix string, n int, at float64) {
	t.Helper()
	group := box("moof", box("traf", fullBox("tfhd", 0, 0x20000, u32(1)), fullBox("tfdt", 1, 0, u64(uint64(at*12800)))))
	if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%s%06d.m4s", prefix, n)), group, 0o600); err != nil {
		t.Fatal(err)
	}
}

// A plan without output, or one FFmpeg's own ending disproves, must not be
// advertised after exit. A copy that failed partway keeps its playlist, so a
// damaged file still plays up to the damage.
func TestCopyGroupAssemblerRequiresTheEndOfThePlan(t *testing.T) {
	for _, tc := range []struct {
		name   string
		last   int
		reject bool
		fail   bool
		demux  bool
	}{
		{name: "FFmpeg cut fewer groups", last: 1, reject: true},
		{name: "the last files disappeared", last: 3},
		{name: "no output", last: -1},
		{name: "failed process left a playable prefix", last: 1, fail: true},
		{name: "exit zero with a final demux error", last: 1, fail: true, demux: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			a, prefix, rejected := rejectableRun(t, dir)
			if tc.last >= 0 {
				writeCopyGroups(t, dir, prefix, 2)
				manifest := fmt.Sprintf("#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:%d\n#EXTINF:2,\n%s%06d.m4s\n#EXT-X-ENDLIST\n", tc.last, prefix, tc.last)
				if err := os.WriteFile(filepath.Join(dir, copyGroupPlaylist), []byte(manifest), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			s := &TranscodeSession{outputDir: dir, opts: plannedOpts(), copyPlan: a.plan, copyGroups: a, running: true, done: make(chan struct{})}
			program := "true"
			var paused pausedGroupReader
			if tc.fail {
				if !tc.demux {
					program = "false"
				}
				writeCopyGroup(t, dir, prefix, 2, 4)
				paused = pausedGroupReader{a.run.reader, make(chan struct{}), make(chan struct{})}
				a.run.reader = paused
			}
			cmd := exec.CommandContext(t.Context(), program)
			if tc.demux {
				// A seek can stop this run before the logger finishes
				// handling a split line with no trailing newline.
				stderr := s.newStderrWriter(t.Context(), cmd)
				_, _ = stderr.Write([]byte("Error during de"))
				if a.failed() {
					t.Fatal("incomplete diagnostic marked a healthy run as failed")
				}
				_, _ = stderr.Write([]byte("muxing: Input/output error"))
				if !a.failed() {
					t.Error("copy remained playable after a demux failure")
				}
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			exited := make(chan struct{})
			go s.monitorFFmpeg(t.Context(), cmd, s.done, func() { close(exited) }, s.opts, nil, time.Now())
			if tc.fail {
				// The exit is known while the last groups are still being read.
				<-exited
				select {
				case <-paused.reading:
				case <-s.done:
					t.Fatal("process completed before reading its last group")
				}
				close(paused.resume)
			}
			<-s.done
			if err := s.WaitError(); err == nil || errors.Is(err, errGroupsMismatchPlan) != tc.reject || rejected() != tc.reject {
				t.Fatalf("exit error %v, rejected %v, want rejection %v", err, rejected(), tc.reject)
			}
			if tc.last >= 0 && !tc.reject {
				if _, err := s.GetManifest(); err != nil {
					t.Errorf("damaged file no longer starts: %v", err)
				}
				if _, err := s.BuildPlaybackManifest("segment/", ""); err != nil {
					t.Errorf("damaged file lost its playlist: %v", err)
				}
				return
			}
			if _, err := s.BuildPlaybackManifest("segment/", ""); !errors.Is(err, ErrTranscodeFailed) {
				t.Fatalf("incomplete playlist still available: %v", err)
			}
		})
	}
}

// A seek can cancel the monitor while Wait drains a failed process's
// stderr. Earlier groups are still useful, but the final group can be short.
func TestCopyGroupAssemblerSeekAfterFailedExit(t *testing.T) {
	dir := t.TempDir()
	a, prefix, rejected := rejectableRun(t, dir)
	writeCopyGroups(t, dir, prefix, 3)
	if err := a.scan(t.Context(), "", false); err != nil {
		t.Fatal(err)
	}
	if !a.segmentOnDisk(2) {
		t.Fatal("expected all three segments before the exit report")
	}

	s := &TranscodeSession{outputDir: dir, opts: plannedOpts(), copyPlan: a.plan, copyGroups: a, running: true, done: make(chan struct{})}
	cmd := exec.CommandContext(t.Context(), "false")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Only the monitor sees cancellation. The process reports its own error.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s.monitorFFmpeg(ctx, cmd, s.done, func() {}, s.opts, nil, time.Now())
	if !a.segmentOnDisk(1) || a.segmentOnDisk(2) || rejected() {
		t.Fatal("a failed copy must discard just the suspect last segment")
	}
}

// FFmpeg opens its input after the planner checks the index. The first
// group must still belong to the source used to plan the playlist.
func TestCopyGroupAssemblerChecksSourceBeforePublishing(t *testing.T) {
	dir := t.TempDir()
	a, prefix, rejected := rejectableRun(t, dir)
	opts := plannedOpts()
	opts.InputPath = a.plan.file.Path
	a.plan.sourceRevision = copyRevision(a.plan.file.Revision)
	if a.plan.sourceRevision == "" {
		t.Skip("the filesystem does not supply a file revision")
	}
	replaceCopyFixture(t)(opts.InputPath)
	writeCopyGroups(t, dir, prefix, 4)
	s := &TranscodeSession{outputDir: dir, opts: opts, copyPlan: a.plan, copyGroups: a, running: true, done: make(chan struct{})}
	cmd := exec.CommandContext(t.Context(), "true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	s.monitorFFmpeg(t.Context(), cmd, s.done, func() {}, opts, nil, time.Now())
	if !errors.Is(s.WaitError(), ErrKeyframePlanChanged) || a.segmentOnDisk(0) || rejected() {
		t.Fatalf("after replacement: error %v, published %v, rejected %v", s.WaitError(), a.segmentOnDisk(0), rejected())
	}
}

func TestCopyGroupAssemblerRestartDuringPrune(t *testing.T) {
	dir := t.TempDir()
	a, prefix, _ := rejectableRun(t, dir)
	writeCopyGroups(t, dir, prefix, 4)
	if err := a.scan(t.Context(), "", true); err != nil {
		t.Fatal(err)
	}
	// The old pruner unlinked the file but has not yet called forget.
	if err := os.Remove(filepath.Join(dir, plannedSegmentName(2))); err != nil {
		t.Fatal(err)
	}
	a.startRun(2, "copy", 1)
	s := &TranscodeSession{outputDir: dir, opts: plannedOpts(), copyPlan: a.plan, copyGroups: a, running: true}
	if _, err := s.GetManifest(); !errors.Is(err, ErrManifestNotReady) {
		t.Errorf("replacement with no segment 2: %v", err)
	}
	a.forget(2, 0)
	if d := s.SegmentRecoveryDecision(2, time.Now()); !d.Wait {
		t.Fatalf("second restart for the same missing segment: %s", d.Reason)
	}
}

// A storage fault can leave an empty file behind an assembled bit. A
// replacement run starting earlier must rebuild it when it reaches it.
func TestCopyGroupAssemblerRebuildsEmptySegment(t *testing.T) {
	dir := t.TempDir()
	a, prefix, _ := rejectableRun(t, dir)
	writeCopyGroups(t, dir, prefix, 4)
	if err := a.scan(t.Context(), "", true); err != nil {
		t.Fatal(err)
	}
	s := &TranscodeSession{outputDir: dir, opts: plannedOpts(), copyPlan: a.plan, copyGroups: a, generationStartedAt: time.Now()}
	name := plannedSegmentName(2)
	if err := os.Truncate(filepath.Join(dir, name), 0); err != nil {
		t.Fatal(err)
	}
	if lease, err := s.OpenSegment(name); !errors.Is(err, ErrSegmentNotFound) {
		if lease != nil {
			_ = lease.Close()
		}
		t.Fatalf("opening empty segment: %v", err)
	}
	if d := s.SegmentRecoveryDecision(2, time.Now()); d.Wait || !d.RestartOnTimeout {
		t.Errorf("empty segment blocked recovery: %+v", d)
	}
	if s.plannedRunCoversSince(2, s.generationStartedAt.Add(-time.Second)) {
		t.Error("a newer run with an empty segment prevented recovery")
	}

	prefix = a.startRun(0, "copy", 1)
	writeCopyGroups(t, dir, prefix, 3)
	if err := a.scan(t.Context(), "", true); err != nil {
		t.Fatal(err)
	}
	lease, err := s.OpenSegment(name)
	if err != nil {
		t.Fatalf("replacement run left segment unavailable: %v", err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
}

type pausedSecondJoin struct {
	copyGroupReader
	blocked, resume chan struct{}
	joins           int
}

func (r *pausedSecondJoin) join(w io.Writer, groups [][]byte, shift float64) error {
	r.joins++
	if r.joins == 2 {
		close(r.blocked)
		<-r.resume
	}
	return r.copyGroupReader.join(w, groups, shift)
}

func TestCopyGroupAssemblerDoesNotBlockOnSecondWrite(t *testing.T) {
	dir := t.TempDir()
	a, prefix, _ := rejectableRun(t, dir)
	writeCopyGroups(t, dir, prefix, 2)
	writer := &pausedSecondJoin{copyGroupReader: a.run.reader, blocked: make(chan struct{}), resume: make(chan struct{})}
	a.run.reader = writer
	s := &TranscodeSession{outputDir: dir, opts: plannedOpts(), copyPlan: a.plan, copyGroups: a, running: true}
	done := make(chan error, 1)
	go func() { done <- a.scan(t.Context(), "", false) }()
	select {
	case err := <-done:
		t.Fatalf("scan ended before second write: %v", err)
	case <-writer.blocked:
	}
	ready := make(chan error, 1)
	go func() {
		_, err := s.GetManifest()
		a.forget(1, 0)
		ready <- err
	}()
	select {
	case err := <-ready:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(3 * time.Second):
		t.Error("second write blocked the manifest request")
	}
	close(writer.resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, plannedSegmentName(1))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("write republished a pruned segment: %v", err)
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
	writeCopyGroups(t, dir, prefix, 2)
	if err := a.scan(t.Context(), "", false); err != nil {
		t.Fatal(err)
	}
	if !a.hasSegment(0) {
		t.Fatal("segment 0 not assembled before the restart")
	}
	writeCopyGroup(t, dir, prefix, 2, 4)

	ctx, cancel := context.WithCancel(t.Context())
	s := &TranscodeSession{outputDir: dir, opts: plannedOpts(), copyPlan: plan, copyGroups: a, running: true, done: make(chan struct{})}
	cmd := exec.CommandContext(ctx, "sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Hold assembly until FFmpeg is stopped, as a restart stops it.
	a.mu.Lock()
	exited := make(chan struct{})
	go s.monitorFFmpeg(ctx, cmd, s.done, func() { close(exited) }, s.opts, nil, time.Now())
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

// The process can exit before a restart cancels it. Cancellation while
// joining the last files must leave the remaining groups for cleanup.
func TestCopyGroupAssemblerStopsJoiningAfterProcessExit(t *testing.T) {
	dir := t.TempDir()
	a, prefix, _ := rejectableRun(t, dir)
	writeCopyGroups(t, dir, prefix, 4)
	writer := &pausedSecondJoin{copyGroupReader: a.run.reader, blocked: make(chan struct{}), resume: make(chan struct{})}
	a.run.reader = writer
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := exec.CommandContext(ctx, "true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	s := &TranscodeSession{outputDir: dir, opts: plannedOpts(), copyPlan: a.plan, copyGroups: a, running: true, done: make(chan struct{})}
	exited := make(chan struct{})
	go s.monitorFFmpeg(ctx, cmd, s.done, func() { close(exited) }, s.opts, nil, time.Now())
	<-exited
	select {
	case <-writer.blocked:
	case <-s.done:
		t.Fatalf("run ended before the second join: %v", s.WaitError())
	}
	cancel()
	close(writer.resume)
	awaitTranscodeProcessExit(t, s, "canceled assembly")
	if writer.joins != 2 || !a.segmentOnDisk(0) || a.segmentFileReady(1) {
		t.Fatalf("canceled during second join: joined %d, first ready %v, second ready %v", writer.joins, a.segmentOnDisk(0), a.segmentFileReady(1))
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
	writeCopyGroup(t, dir, prefix, 0, 0)
	writeCopyGroup(t, dir, prefix, 1, 0.5)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := exec.CommandContext(ctx, "sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	s := &TranscodeSession{outputDir: dir, opts: plannedOpts(), copyPlan: plan, copyGroups: a, running: true,
		done: make(chan struct{}), cancel: cancel}
	go s.monitorFFmpeg(ctx, cmd, s.done, func() {}, s.opts, nil, time.Now())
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
		// Rounding places two distinct groups within 5 ms of one cue.
		"two groups at one cue": {groups: []float64{0, 2, 2 + 51.0/12800, 4, 6}, reject: true},
		// The Cues list a keyframe FFmpeg didn't cut at.
		"skipped keyframe": {groups: []float64{0, 2, 6}, reject: true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			a, prefix, rejected := rejectableRun(t, dir)
			for n, at := range tc.groups {
				// The first two groups are already playable when the last
				// reveals whether the plan matches the file.
				if n == 2 {
					if err := a.scan(t.Context(), "", false); err != nil {
						t.Fatal(err)
					}
				}
				writeCopyGroup(t, dir, prefix, n, at)
			}
			err := a.scan(t.Context(), "", false)
			if rejected() != tc.reject || (err != nil) != tc.reject {
				t.Fatalf("scan err %v, rejected %v; want rejected %v", err, rejected(), tc.reject)
			}
			if tc.reject {
				s := &TranscodeSession{opts: plannedOpts(), copyPlan: a.plan, copyGroups: a, running: true}
				if _, got := s.GetManifest(); !errors.Is(got, ErrManifestNotReady) {
					t.Fatalf("broken plan during shutdown: %v", got)
				}
				s.running, s.waitErr = false, err
				if _, got := s.GetManifest(); !errors.Is(got, ErrTranscodeFailed) {
					t.Fatalf("broken plan after exit: %v", got)
				}
				if _, got := s.BuildPlaybackManifest("segment/", ""); !errors.Is(got, ErrTranscodeFailed) {
					t.Fatalf("published a rejected plan: %v", got)
				}
			}
		})
	}
}

// A successful source recheck after chmod changes the key later playbacks
// look up. A run that disproves the Cues must reject that version.
func TestCopyGroupAssemblerRejectsRecheckedVersion(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not support Unix permission bits")
	}
	dir := t.TempDir()
	a, prefix, rejected := rejectableRun(t, dir)
	opts := plannedOpts()
	opts.InputPath = a.plan.file.Path
	idx := keyframes.Index{Keyframes: a.plan.keyframes, VideoEnd: 8, File: a.plan.file, Sample: []byte("same index")}
	stubKeyframeIndex(t, idx, nil)
	a.plan = planOrNil(t, opts)
	if a.plan == nil {
		t.Fatal("no plan before changing permissions")
	}
	if err := os.Chmod(opts.InputPath, 0o640); err != nil {
		t.Fatal(err)
	}
	idx.File = copyTestVersion(t, opts.InputPath)
	if idx.File.Revision == a.plan.file.Revision {
		t.Skip("chmod did not change the file revision")
	}
	stubKeyframeIndex(t, idx, nil)
	writeCopyGroup(t, dir, prefix, 0, 0)
	writeCopyGroup(t, dir, prefix, 1, 1)
	if err := a.scan(t.Context(), opts.InputPath, true); !errors.Is(err, errGroupsMismatchPlan) || !rejected() {
		t.Fatalf("scan error %v, current revision rejected %v", err, rejected())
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
	if err := a.scan(t.Context(), "", false); !errors.Is(err, errPlannedSegmentTooLarge) {
		t.Fatalf("scan err %v; want errPlannedSegmentTooLarge", err)
	}
	if rejected() {
		t.Error("the file's keyframe index was rejected")
	}
	if planOrNil(t, plannedOpts()) != nil {
		t.Error("the file was planned again")
	}
}

// Every restart would stop at the same oversized segment. Refuse the playlist
// even with earlier segments ready, so a new start uses FFmpeg's own.
func TestCopyGroupAssemblerRefusesAPlanWithALaterOversizedSegment(t *testing.T) {
	dir := t.TempDir()
	a, prefix, _ := rejectableRun(t, dir)
	writeCopyGroups(t, dir, prefix, 2)
	if err := a.scan(t.Context(), "", false); err != nil {
		t.Fatal(err)
	}
	if !a.hasSegment(0) {
		t.Fatal("the first segment was not assembled")
	}
	// Sparse: the scan stats it and never reads it.
	path := filepath.Join(dir, prefix+"000002.m4s")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, maxPlannedSegmentBytes+1); err != nil {
		t.Fatal(err)
	}
	if err := a.scan(t.Context(), "", false); !errors.Is(err, errPlannedSegmentTooLarge) {
		t.Fatalf("scan err %v; want errPlannedSegmentTooLarge", err)
	}
	s := &TranscodeSession{opts: plannedOpts(), copyPlan: a.plan, copyGroups: a}
	if _, err := s.BuildPlaybackManifest("segment/", ""); !errors.Is(err, ErrTranscodeFailed) {
		t.Fatalf("published a plan that cannot finish: %v", err)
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
	plan := &copySegmentPlan{durations: []float64{2, 2, 2, 2}, keyframes: []float64{0, 2, 4, 6}, firstKey: []int{0, 1, 2, 3},
		file: copyTestVersion(t, source)}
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

func copyTestVersion(t *testing.T, source string) keyframes.Version {
	t.Helper()
	f, err := os.Open(source)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	return keyframes.SourceVersion(source, f, info)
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
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		err = a.placeLocked(a.run, copyGroupFile{path: path, at: plan.keyframes[i], info: info})
		if i < 2 && err != nil {
			t.Fatalf("group %d within its own segment budget: %v", i, err)
		}
		if i == 2 && !errors.Is(err, errPlannedSegmentTooLarge) {
			t.Fatalf("incomplete segment over budget: got %v, want errPlannedSegmentTooLarge", err)
		}
	}
}

// A previous scan used the first group's timestamp to place it on the plan.
// Reopening its name must not publish media from a different group.
func TestCopyGroupAssemblerRejectsReplacedGroup(t *testing.T) {
	dir := t.TempDir()
	a, prefix, rejected := rejectableRun(t, dir)
	path := filepath.Join(dir, prefix+"000000.m4s")
	group := box("moof", box("traf", fullBox("tfhd", 0, 0x20000, u32(1)), fullBox("tfdt", 1, 0, u64(0))))
	group = append(group, box("mdat", make([]byte, 32<<10))...)
	if err := os.WriteFile(path, group, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.scan(t.Context(), "", false); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	other := path + ".tmp"
	group[len(group)-1]++
	if err := os.WriteFile(other, group, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(other, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(other, path); err != nil {
		t.Fatal(err)
	}
	writeCopyGroup(t, dir, prefix, 1, 2)
	if err := a.scan(t.Context(), "", true); err == nil || !a.failed() || a.segmentFileReady(0) || rejected() {
		t.Fatalf("changed group: error %v, published %v, rejected source %v", err, a.segmentFileReady(0), rejected())
	}
}
