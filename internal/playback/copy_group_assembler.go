package playback

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/playback/keyframes"
)

// A keyframe-planned copy session (copy_keyframe_plan.go) has FFmpeg cut at
// every keyframe, so each file it writes holds one keyframe group, and joins
// the groups into the planned segments. A group's boundaries don't depend on
// where FFmpeg started, so a seek can restart FFmpeg anywhere and the segments
// it yields still match the playlist the player has (#1466).
//
// Each FFmpeg run writes its groups as gop<run>_NNNNNN<ext>. The assembler
// reads where each group starts (its first video presentation time), maps it
// to a keyframe of the plan, and once every keyframe of a planned segment has
// its group, joins them into seg_NNNNN<ext> and removes the groups. Assembled
// segments belong to the plan, not to a run, so they outlive restarts. The
// container the groups are packaged in (copyGroupFormat) decides only how a
// group's start is read and how groups are joined and shifted.

// groupTimeTolerance is how far a group's start, after the run's offset, may
// sit from the keyframe it maps to: rounding through the fMP4 timescale.
// MPEG-TS's 90 kHz clock is finer.
const groupTimeTolerance = 0.005

// copyGroupScanInterval is how often a running FFmpeg's new groups are read.
const copyGroupScanInterval = 50 * time.Millisecond

// copyGroupFormat is the container a planned session's groups and segments
// are packaged in: fMP4 (copy_fmp4.go) or MPEG-TS (copy_mpegts.go).
type copyGroupFormat struct {
	// ext is the file extension of the groups and of the segments.
	ext string
	// newReader returns the reader of one run's groups, which FFmpeg writes
	// in the session's output directory dir.
	newReader func(dir string) copyGroupReader
}

// copyGroupReader reads one FFmpeg run's groups and joins them into planned
// segments.
type copyGroupReader interface {
	// start returns where a group starts: its first video frame's
	// presentation time, in seconds on the run's output timeline.
	start(group []byte) (float64, error)
	// join joins a segment's groups, in order, into the segment, moved shift
	// seconds later on its timeline.
	join(groups [][]byte, shift float64) ([]byte, error)
}

// segmentName is planned segment n's file name.
func (f copyGroupFormat) segmentName(n int) string {
	return fmt.Sprintf("seg_%05d%s", n, f.ext)
}

type copyGroupAssembler struct {
	dir    string
	plan   *copySegmentPlan
	format copyGroupFormat

	mu        sync.Mutex
	assembled []bool
	run       *copyGroupRun
	runs      int
	// audioKey is the audio recipe of the assembled segments.
	audioKey string
	// timeline is the offset of the first run to place a group: every run's
	// segments are shifted onto it, so segments from different runs line
	// up. A run from the file's start is shifted by the source's B-frame
	// delay and a seek restart isn't, which would otherwise leave a step
	// where their segments meet. It is kept in the plan record, so a session
	// rebuilt in the same directory keeps it whichever run places first.
	timeline     float64
	haveTimeline bool
	// timelineSet closes once the timeline is known.
	timelineSet chan struct{}
	// stopped is set when the current run's FFmpeg was stopped to replace or
	// close the session (stopRun). It is read without mu, so a scan already
	// assembling gives up between segments.
	stopped atomic.Bool
}

// copyGroupRun is one FFmpeg run's progress.
type copyGroupRun struct {
	prefix string
	// startSegment is the segment the run was started for.
	startSegment int
	// head is the highest segment present contiguously from startSegment
	// when progress last looked. The pruner removing segments behind the
	// player doesn't lower it; only a new run starts it again.
	head     int
	reader   copyGroupReader
	anchored bool
	// pending holds the run's first groups until they show which keyframe
	// the run starts at (anchorLocked).
	pending []copyGroupFile
	// offset is the run's constant shift between a group's presentation time
	// and its source keyframe time, in seconds.
	offset float64
	// shift moves the run's segments onto the session's timeline.
	shift float64
	// anchorKey is the keyframe the run's first group starts at, and lastKey
	// the latest keyframe it has placed a group for, or -1.
	anchorKey, lastKey int
	nextFile           int
	// groups maps a keyframe index to the group file that starts there.
	groups map[int]string
	// segmentBytes tracks the groups still on disk for each segment.
	// Reject an oversized segment before waiting for its last keyframe.
	segmentBytes   map[int]int64
	lastProducedAt time.Time
	broken         bool
	// pruned holds the segments the pruner removed during this run. The
	// pruner never visits a number behind its cursor again in this
	// generation, so a segment rebuilt there would stay for good.
	pruned map[int]bool
	// generation is the session's segmentGeneration the run was started
	// for. A prune pass checked against another generation doesn't mark it.
	generation uint64
}

// copyGroupFile is a group file and its first video presentation time on the
// container's timeline.
type copyGroupFile struct {
	path string
	at   float64
}

// newCopyGroupAssembler starts a session's assembly. Planned segments already
// in dir are left from a process that died without cleaning up (a rebuilt
// session reuses the directory). Their run's timeline and audio recipe aren't
// known here, so they could neither be lined up with new runs nor dropped when
// the audio changes; remove them, and the first run assembles them again.
func newCopyGroupAssembler(dir string, plan *copySegmentPlan) *copyGroupAssembler {
	format := plan.groupFormat()
	removeInheritedSegments(dir, format)
	a := &copyGroupAssembler{dir: dir, plan: plan, format: format, assembled: make([]bool, len(plan.durations)), timelineSet: make(chan struct{})}
	if plan.timeline != nil {
		a.timeline, a.haveTimeline = *plan.timeline, true
		close(a.timelineSet)
	}
	return a
}

// planTimelineWait bounds how long a restart waits for the run it replaces to
// set the session's timeline (awaitTimeline). A copy from the start places its
// first two groups within moments.
const planTimelineWait = 3 * time.Second

// awaitTimeline waits, up to planTimelineWait, until a run has set the
// session's timeline or the FFmpeg writing the current run has exited (done).
// A session rebuilt without its plan record starts again from the beginning,
// and a request far ahead restarts it at once: had that seek run set the
// timeline, its segments would sit a B-frame delay off the ones the player
// already has from the original from-start run.
func (a *copyGroupAssembler) awaitTimeline(ctx context.Context, done <-chan struct{}) {
	timer := time.NewTimer(planTimelineWait)
	defer timer.Stop()
	select {
	case <-a.timelineSet:
	case <-done:
	case <-timer.C:
	case <-ctx.Done():
	}
}

func removeInheritedSegments(dir string, format copyGroupFormat) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		var n int
		if _, err := fmt.Sscanf(name, "seg_%05d"+format.ext, &n); err == nil && name == format.segmentName(n) {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

// startRun begins a new FFmpeg run for startSegment and returns the file
// prefix its groups use. Groups the previous run left are removed. Assembled
// segments stay, unless the run emits another audio recipe (audioRecipeKey):
// then they no longer match the stream and are removed too.
func (a *copyGroupAssembler) startRun(startSegment int, audioKey string, generation uint64) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.removeGroupsLocked()
	a.stopped.Store(false)
	if a.audioKey != audioKey {
		a.audioKey = audioKey
		for n, done := range a.assembled {
			if done {
				_ = os.Remove(filepath.Join(a.dir, a.format.segmentName(n)))
				a.assembled[n] = false
			}
		}
	}
	startSegment = min(max(startSegment, 0), len(a.assembled)-1)
	a.runs++
	a.run = &copyGroupRun{
		prefix:       fmt.Sprintf("gop%d_", a.runs),
		startSegment: startSegment,
		head:         startSegment - 1,
		reader:       a.format.newReader(a.dir),
		lastKey:      -1,
		groups:       map[int]string{},
		segmentBytes: map[int]int64{},
		generation:   generation,
	}
	return a.run.prefix
}

func (a *copyGroupAssembler) removeGroupsLocked() {
	entries, err := os.ReadDir(a.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "gop") && (strings.HasSuffix(name, a.format.ext) || strings.HasSuffix(name, a.format.ext+".tmp")) ||
			name == copyGroupPlaylist || name == copyGroupPlaylist+".tmp" {
			_ = os.Remove(filepath.Join(a.dir, name))
		}
	}
}

// copyGroupPlaylist is FFmpeg's own playlist for the groups. Nothing reads it;
// its list size is small so FFmpeg doesn't rewrite a growing file per group.
const copyGroupPlaylist = "groups.m3u8"

// plannedSegmentName is planned segment n's file name in an fMP4 session.
func plannedSegmentName(n int) string {
	return fmp4Groups.segmentName(n)
}

// watch scans the current run's groups until done closes, then once more for
// the groups FFmpeg wrote last. When the run stops assembling, it calls stop,
// since the rest of FFmpeg's output would be thrown away, and returns why.
func (a *copyGroupAssembler) watch(done <-chan struct{}, stop func()) error {
	ticker := time.NewTicker(copyGroupScanInterval)
	defer ticker.Stop()
	var failed error
	scan := func(final bool) {
		if err := a.scan(final); err != nil && failed == nil {
			failed = err
			stop()
		}
	}
	for {
		select {
		case <-done:
			scan(true)
			return failed
		case <-ticker.C:
			scan(false)
		}
	}
}

// stopRun stops assembling the current run, whose FFmpeg was stopped to
// replace or close the session. FFmpeg can copy well ahead of the assembler,
// and joining the groups it wrote ahead would hold up the restart that
// replaces the run for nothing: the next run's startRun removes them.
func (a *copyGroupAssembler) stopRun() {
	a.stopped.Store(true)
}

// scan reads the run's new groups and assembles every segment whose groups
// are all present. It returns the error that stops the run's assembly, once.
// The final scan, after FFmpeg exits, anchors a run whose groups never
// settled its first keyframe.
func (a *copyGroupAssembler) scan(final bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	run := a.run
	if run == nil || run.broken {
		return nil
	}
	// A stopped run still reads groups until it is anchored: its first
	// groups may set the session's timeline (awaitTimeline).
	for !a.stopped.Load() || !run.anchored {
		name := fmt.Sprintf("%s%06d%s", run.prefix, run.nextFile, a.format.ext)
		path := filepath.Join(a.dir, name)
		info, err := os.Stat(filepath.Clean(path))
		if err != nil {
			// The next group isn't written yet. FFmpeg renames each finished
			// group into place, so a present file is complete.
			break
		}
		if info.Size() > maxPlannedSegmentBytes {
			return a.breakRun(run, name, fmt.Errorf("%w: %d bytes", errPlannedSegmentTooLarge, info.Size()))
		}
		data, err := os.ReadFile(filepath.Clean(path))
		if err != nil {
			break
		}
		if err := a.mapGroupLocked(run, path, data); err != nil {
			return a.breakRun(run, name, err)
		}
		run.nextFile++
	}
	if final && !run.anchored && len(run.pending) > 0 {
		if err := a.anchorLocked(run, true); err != nil {
			return a.breakRun(run, filepath.Base(run.pending[len(run.pending)-1].path), err)
		}
	}
	return a.assembleLocked(run)
}

// errGroupsMismatchPlan marks FFmpeg cutting where the plan doesn't. The plan
// comes from the file's Cues, which only a few sampled clusters vouch for
// (#2453), so Cues that leave out keyframes, or list ones that aren't, show
// up here.
var errGroupsMismatchPlan = errors.New("FFmpeg's keyframe groups don't match the keyframe playlist")

// maxPlannedSegmentBytes bounds one planned segment. Assembly holds a
// segment's groups in memory and then the joined segment, where FFmpeg's own
// playlist streams each segment to disk, so without it a source whose
// keyframes are far apart, such as one made with a single keyframe, could
// make one playback take as much memory as the file. A segment of a real
// source, a few seconds between keyframes, is far smaller.
const maxPlannedSegmentBytes = 256 << 20

// errPlannedSegmentTooLarge marks a group, or a segment's groups, larger than
// maxPlannedSegmentBytes.
var errPlannedSegmentTooLarge = errors.New("keyframe groups too large to assemble in memory")

// rejectPlannedFile keeps later playbacks of a plan's file version on
// FFmpeg's playlist when err shows the version can't be served from a plan.
// Groups that don't match the plan show that its keyframe index is wrong, so
// the index is rejected (keyframes.Reject). A segment too large to assemble
// comes from an index that is right, which the HEVC IDR primer
// (findRemuxIDRPrimer) still reads, so only planning skips that version
// (plannedSegmentTooLarge). A plan rebuilt from its record doesn't know the
// version and rejects nothing; the next fresh playback of the file checks it
// again.
func rejectPlannedFile(file keyframes.Version, err error) {
	switch {
	case errors.Is(err, errGroupsMismatchPlan):
		keyframes.Reject(file)
	case errors.Is(err, errPlannedSegmentTooLarge):
		markTooLargeToPlan(file)
	}
}

// tooLargeToPlan holds the file versions a run found a segment too large to
// assemble in; planFromKeyframeIndex doesn't plan them. It is in memory, like
// keyframes.Reject's record, so a restart plans such a file once more.
var tooLargeToPlan = struct {
	sync.Mutex
	files map[keyframes.Version]struct{}
}{files: map[keyframes.Version]struct{}{}}

// maxTooLargeToPlan bounds tooLargeToPlan. A forgotten version is planned
// once more and stops again at the same segment.
const maxTooLargeToPlan = 1024

func markTooLargeToPlan(file keyframes.Version) {
	if file == (keyframes.Version{}) {
		return
	}
	tooLargeToPlan.Lock()
	defer tooLargeToPlan.Unlock()
	if len(tooLargeToPlan.files) >= maxTooLargeToPlan {
		for k := range tooLargeToPlan.files {
			delete(tooLargeToPlan.files, k)
			break
		}
	}
	tooLargeToPlan.files[file] = struct{}{}
}

// plannedSegmentTooLarge reports a file version with a segment too large to
// assemble (errPlannedSegmentTooLarge).
func plannedSegmentTooLarge(file keyframes.Version) bool {
	tooLargeToPlan.Lock()
	defer tooLargeToPlan.Unlock()
	_, ok := tooLargeToPlan.files[file]
	return ok
}

// breakRun stops a run's assembly at a group it can't place, and keeps later
// playbacks of the file off a plan when the error says to (rejectPlannedFile).
func (a *copyGroupAssembler) breakRun(run *copyGroupRun, group string, err error) error {
	slog.Warn("keyframe playlist: can't place an FFmpeg keyframe group; this run stops assembling",
		"component", "playback", "group", group, "error", err)
	run.broken = true
	rejectPlannedFile(a.plan.file, err)
	return fmt.Errorf("place keyframe group %s: %w", group, err)
}

func (a *copyGroupAssembler) mapGroupLocked(run *copyGroupRun, path string, data []byte) error {
	at, err := run.reader.start(data)
	if err != nil {
		return err
	}
	// FFmpeg's output starts at zero (-start_at_zero): it subtracts the
	// source's start time, while the keyframe times are the container's.
	// The start is the earliest stream's, so it can be before the first
	// keyframe.
	at += a.plan.inputStart
	if !run.anchored {
		// Which keyframe the run starts at is known once the next groups
		// show how far apart they are.
		run.pending = append(run.pending, copyGroupFile{path: path, at: at})
		if len(run.pending) < 2 {
			return nil
		}
		return a.anchorLocked(run, false)
	}
	return a.placeLocked(run, path, at)
}

// anchorGroups bounds how many groups a run holds back while their keyframe
// is ambiguous. Groups at evenly spaced keyframes fit more than one; past
// this many, the latest that fits is taken.
const anchorGroups = 8

// anchorShift bounds the shifts that make a run's first keyframe ambiguous.
// A run is shifted by a B-frame delay at most, so of two keyframes the
// groups fit, one that would put the shift past this is not a contender.
const anchorShift = 0.5

// anchorLocked places a run's pending groups once they show the keyframe the
// run starts at, and fixes the run's offset from them. It waits for more
// groups while that is ambiguous, unless final.
//
// The first group starts at the keyframe FFmpeg's seek landed on: one at or
// before its start, since the run's timestamps are the source's shifted
// later, never earlier (a B-frame delay, the gap between the file's start and
// its first keyframe, or none), and at or before the keyframe the seek aimed
// at. When keyframes are closer together than the shift, more than one fits.
// Consecutive groups start at consecutive keyframes, so the keyframe it is
// has the gaps to the following keyframes the groups have to the first. Of
// those, it waits while more than one would leave a shift within
// anchorShift. With a single group, or groups that still fit more than one,
// the latest is taken: the smallest shift. A run from the start is anchored
// at the first keyframe.
func (a *copyGroupAssembler) anchorLocked(run *copyGroupRun, final bool) error {
	keys := a.plan.keyframes
	first := run.pending[0]
	last := min(sort.SearchFloat64s(keys, first.at+groupTimeTolerance)-1, a.plan.restartKeyframe(run.startSegment))
	if last < 0 {
		return fmt.Errorf("%w: first group at %.3fs precedes every keyframe", errGroupsMismatchPlan, first.at)
	}
	fits := func(k int) bool {
		for j, g := range run.pending[1:] {
			next := k + j + 1
			if next >= len(keys) || math.Abs(keys[next]-keys[k]-(g.at-first.at)) > 2*groupTimeTolerance {
				return false
			}
		}
		return true
	}
	i, near := -1, 0
	for k := last; k >= 0 && (i < 0 || first.at-keys[k] <= anchorShift); k-- {
		if !fits(k) {
			continue
		}
		if i < 0 {
			i = k
		}
		if first.at-keys[k] <= anchorShift {
			near++
		}
	}
	if i < 0 {
		return fmt.Errorf("%w: groups at %.3fs to %.3fs match no consecutive keyframes", errGroupsMismatchPlan,
			first.at, run.pending[len(run.pending)-1].at)
	}
	if near > 1 && !final && len(run.pending) < anchorGroups {
		return nil
	}
	run.offset = first.at - keys[i]
	run.anchorKey = i
	run.anchored = true
	pending := run.pending
	run.pending = nil
	if !a.haveTimeline {
		a.timeline, a.haveTimeline = run.offset, true
		close(a.timelineSet)
		a.recordTimelineLocked()
	}
	run.shift = a.timeline - run.offset
	for _, g := range pending {
		if err := a.placeLocked(run, g.path, g.at); err != nil {
			return err
		}
	}
	return nil
}

// timelineOffset returns the session's timeline once a run has set it.
func (a *copyGroupAssembler) timelineOffset() (float64, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.timeline, a.haveTimeline
}

// recordTimelineLocked adds the timeline to the session's plan record.
func (a *copyGroupAssembler) recordTimelineLocked() {
	path := filepath.Join(a.dir, copyPlanRecordFile)
	if _, err := os.Stat(path); err != nil {
		// A session without a record (no output directory to keep it in)
		// can't be rebuilt onto its plan anyway.
		return
	}
	plan := *a.plan
	plan.timeline = &a.timeline
	if err := writeCopyPlanRecord(path, &plan); err != nil {
		slog.Warn("keyframe playlist: record timeline", "component", "playback", "error", err)
	}
}

// placeLocked maps an anchored run's group to the keyframe it starts at.
func (a *copyGroupAssembler) placeLocked(run *copyGroupRun, path string, at float64) error {
	keys := a.plan.keyframes
	source := at - run.offset
	i := sort.SearchFloat64s(keys, source)
	if i > 0 && (i == len(keys) || math.Abs(keys[i-1]-source) < math.Abs(keys[i]-source)) {
		i--
	}
	if i >= len(keys) || math.Abs(keys[i]-source) > groupTimeTolerance {
		return fmt.Errorf("%w: group at %.3fs matches no keyframe", errGroupsMismatchPlan, source)
	}
	if run.lastKey >= 0 && i > run.lastKey+1 {
		// FFmpeg cuts at every keyframe, and a run's groups follow one
		// another, so the plan lists keyframes the file doesn't have.
		return fmt.Errorf("%w: FFmpeg cut no group at the keyframe at %.3fs", errGroupsMismatchPlan, keys[run.lastKey+1])
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	n := a.plan.segmentOfKeyframe(i)
	run.segmentBytes[n] += info.Size()
	if run.segmentBytes[n] > maxPlannedSegmentBytes {
		return fmt.Errorf("%w: %d bytes", errPlannedSegmentTooLarge, run.segmentBytes[n])
	}
	run.groups[i] = path
	run.lastKey = max(run.lastKey, i)
	if info.ModTime().After(run.lastProducedAt) {
		run.lastProducedAt = info.ModTime()
	}
	return nil
}

// assembleLocked joins every segment the run has all the groups for. Only
// segments the run's groups fall in are considered. One already assembled
// is rebuilt if its file has gone, unless the pruner removed it during this
// run: then its groups are dropped, and a run restarted at it rebuilds it.
func (a *copyGroupAssembler) assembleLocked(run *copyGroupRun) error {
	for _, n := range slices.Sorted(maps.Keys(run.segmentBytes)) {
		if a.stopped.Load() {
			return nil
		}
		if n < 0 {
			// Groups before a resume's first segment, where FFmpeg's seek
			// landed early: no segment of the plan holds them.
			a.dropGroupsBeforePlanLocked(run)
			continue
		}
		if run.pruned[n] {
			a.dropGroupsLocked(run, n)
			continue
		}
		if a.assembled[n] {
			if _, err := os.Stat(filepath.Join(a.dir, a.format.segmentName(n))); err == nil {
				a.dropGroupsLocked(run, n)
				continue
			}
			a.assembled[n] = false
		}
		first, end := a.plan.keyframeRange(n)
		paths := make([]string, 0, end-first)
		for k := first; k < end; k++ {
			p, ok := run.groups[k]
			if !ok {
				break
			}
			paths = append(paths, p)
		}
		if len(paths) != end-first {
			continue
		}
		if err := a.writeSegmentLocked(run, n, paths); err != nil {
			slog.Warn("keyframe playlist: assemble segment", "component", "playback", "segment", n, "error", err)
			run.broken = true
			rejectPlannedFile(a.plan.file, err)
			return fmt.Errorf("assemble segment %d: %w", n, err)
		}
		a.dropGroupsLocked(run, n)
		a.assembled[n] = true
	}
	return nil
}

// dropGroupsBeforePlanLocked removes the run's groups for keyframes before
// the plan's first segment.
func (a *copyGroupAssembler) dropGroupsBeforePlanLocked(run *copyGroupRun) {
	delete(run.segmentBytes, -1)
	for k, p := range run.groups {
		if k < a.plan.firstKey[0] {
			_ = os.Remove(p)
			delete(run.groups, k)
		}
	}
}

// dropGroupsLocked removes the run's groups for segment n once it exists.
func (a *copyGroupAssembler) dropGroupsLocked(run *copyGroupRun, n int) {
	delete(run.segmentBytes, n)
	first, end := a.plan.keyframeRange(n)
	for k := first; k < end; k++ {
		if p, ok := run.groups[k]; ok {
			_ = os.Remove(p)
			delete(run.groups, k)
		}
	}
}

func (a *copyGroupAssembler) writeSegmentLocked(run *copyGroupRun, n int, paths []string) error {
	var size int64
	for _, p := range paths {
		info, err := os.Stat(filepath.Clean(p))
		if err != nil {
			return err
		}
		size += info.Size()
	}
	if size > maxPlannedSegmentBytes {
		return fmt.Errorf("%w: %d bytes", errPlannedSegmentTooLarge, size)
	}
	groups := make([][]byte, len(paths))
	for i, p := range paths {
		data, err := os.ReadFile(filepath.Clean(p))
		if err != nil {
			return err
		}
		groups[i] = data
	}
	joined, err := run.reader.join(groups, run.shift)
	if err != nil {
		return err
	}
	final := filepath.Join(a.dir, a.format.segmentName(n))
	tmp := final + ".tmp"
	if err := os.WriteFile(tmp, joined, 0o644); err != nil { //nolint:gosec // G306: a served segment, readable like the ones FFmpeg writes beside it.
		return err
	}
	return os.Rename(tmp, final)
}

// forget marks segment n as no longer assembled: a prune pass of the
// session's generation removed it behind the player. Progress doesn't count
// it toward the produced head. The run of that generation doesn't rebuild
// it, since the pruner wouldn't remove it again; a run restarted at it does,
// even when the pass that removed it reports after the restart. A late
// notice leaves alone a segment that run has already rebuilt: the file on
// disk is then the new one.
func (a *copyGroupAssembler) forget(n int, generation uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if n >= 0 && n < len(a.assembled) {
		if _, err := os.Stat(filepath.Join(a.dir, a.format.segmentName(n))); errors.Is(err, os.ErrNotExist) {
			a.assembled[n] = false
		}
	}
	if a.run != nil && a.run.generation == generation {
		if a.run.pruned == nil {
			a.run.pruned = map[int]bool{}
		}
		a.run.pruned[n] = true
	}
}

// progress reports the current run: the segment it started for, the highest
// segment assembled contiguously from there, and when its last group landed.
// hasSegment reports whether planned segment n is assembled.
func (a *copyGroupAssembler) hasSegment(n int) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return n >= 0 && n < len(a.assembled) && a.assembled[n]
}

// segmentOnDisk reports whether planned segment n is assembled and its file
// is still there: the pruner removes the file before it reports the segment
// (forget).
func (a *copyGroupAssembler) segmentOnDisk(n int) bool {
	if !a.hasSegment(n) {
		return false
	}
	_, err := os.Stat(filepath.Join(a.dir, a.format.segmentName(n)))
	return err == nil
}

func (a *copyGroupAssembler) progress() (start, head int, count int, last time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.run == nil {
		return 0, -1, 0, time.Time{}
	}
	start = a.run.startSegment
	head = a.run.head
	for n := head + 1; n < len(a.assembled) && a.assembled[n]; n++ {
		head = n
	}
	a.run.head = head
	for _, done := range a.assembled {
		if done {
			count++
		}
	}
	return start, head, count, a.run.lastProducedAt
}

// runHead reports how far the current run's FFmpeg has got: the last segment
// it has written every group of, or the segment before the one it started
// for, whether or not an earlier run had assembled those segments already.
// It is the run's own progress, which its subtitle cues follow; ok is false
// before it has placed a group.
func (a *copyGroupAssembler) runHead() (head int, ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	run := a.run
	if run == nil || run.lastKey < 0 {
		return 0, false
	}
	head = a.plan.segmentOfKeyframe(run.lastKey)
	if head < 0 {
		// Only groups before a resume's first segment so far.
		return run.startSegment - 1, true
	}
	if _, end := a.plan.keyframeRange(head); run.lastKey < end-1 {
		head--
	}
	return max(head, run.startSegment-1), true
}

// runLead reports how much earlier, on the source's timeline, the current
// run's first video frame is than the start of the segment it started for:
// FFmpeg's seek lands on a keyframe before that segment. ok is false until
// the run is anchored.
func (a *copyGroupAssembler) runLead() (lead float64, ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	run := a.run
	if run == nil || !run.anchored {
		return 0, false
	}
	return a.plan.keyframes[a.plan.firstKey[run.startSegment]] - a.plan.keyframes[run.anchorKey], true
}
