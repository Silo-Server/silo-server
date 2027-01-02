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
)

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

func TestCopyGroupAssemblerAnchorsFreshStartOnFirstGroup(t *testing.T) {
	dir := t.TempDir()
	a, prefix, rejected := rejectableRun(t, dir)

	// Fresh start at segment 0 (restartKeyframe(0) == 0): a single group
	// anchors immediately and assembles seg_00000 without waiting for GOP 1.
	writeCopyGroup(t, dir, prefix, 0, 0)
	if err := a.scan(t.Context(), "", false); err != nil {
		t.Fatalf("scan after group 0: %v", err)
	}
	if !a.segmentOnDisk(0) {
		t.Fatal("seg_00000 was not assembled after the first group of a fresh start")
	}
	if a.firstSegmentReady() != nil {
		t.Fatal("run.ready was not closed after assembling seg_00000")
	}

	// Strict placeLocked validation still rejects a mismatched second group.
	writeCopyGroup(t, dir, prefix, 1, 0.5)
	if err := a.scan(t.Context(), "", false); !errors.Is(err, errGroupsMismatchPlan) {
		t.Fatalf("mismatched group 1 error = %v, want %v", err, errGroupsMismatchPlan)
	}
	if !rejected() {
		t.Fatal("mismatched group 1 did not reject the file's keyframe index")
	}

	// A mid-stream restart (restartKeyframe(2) == 1 > 0) still waits for 2
	// groups before anchoring so ambiguous keyframes are resolved cleanly.
	midPrefix := a.startRun(2, "copy", 1)
	writeCopyGroup(t, dir, midPrefix, 0, 2)
	if err := a.scan(t.Context(), "", false); err != nil {
		t.Fatalf("mid-stream scan after group 0: %v", err)
	}
	a.mu.Lock()
	anchored := a.run.anchored
	a.mu.Unlock()
	if anchored {
		t.Fatal("mid-stream restart anchored on a single group instead of waiting for 2 groups")
	}
}
