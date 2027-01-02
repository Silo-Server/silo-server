package playback

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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

// Once the run has a playable segment, the assembler can poll less often
// than a request waiting for the first segment.
const (
	copyGroupStartupScanInterval = 2 * time.Millisecond
	copyGroupScanInterval        = 10 * time.Millisecond
)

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
	// join writes the groups in order as one segment, moved shift seconds
	// later on its timeline.
	join(w io.Writer, groups [][]byte, shift float64) error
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
	// A restart can verify a metadata change after the timeline was
	// recorded. Keep the revision in that record current as well.
	recordedRevision string
	// timelineSet closes once the timeline is known.
	timelineSet chan struct{}
	// stopped records that the watcher observed cancellation, even if
	// the process had already exited when the session was replaced.
	stopped atomic.Bool
	// FFmpeg can fail while the watcher is reading earlier, valid groups.
	// Keep draining those groups without advertising a failed playlist.
	processFailed atomic.Bool
}

// copyGroupRun is one FFmpeg run's progress.
type copyGroupRun struct {
	prefix   string
	canceled <-chan struct{}
	// Reject the file this run checked, even if a restart is checking another revision.
	file keyframes.Version
	// startSegment is the segment the run was started for.
	startSegment int
	// ready wakes manifest waiters when the run publishes its first segment.
	ready chan struct{}
	// lastWritten excludes segments reused from an earlier generation.
	lastWritten int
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
	groups map[int]copyGroupFile
	// segmentBytes tracks the groups still on disk for each segment.
	// Reject an oversized segment before waiting for its last keyframe.
	segmentBytes   map[int]int64
	lastProducedAt time.Time
	// Only the watcher reads groups. After a counter mismatch, count
	// before writing every remaining MPEG-TS segment in this run.
	countTS bool
	// A group read can fail outside mu. Manifest waiters check this
	// before FFmpeg has reported its exit.
	broken atomic.Bool
	// disproven records that the run broke because no run can serve this
	// file from the plan, so not even its finished segments vouch for the
	// playlist. A new start keeps FFmpeg's own.
	disproven atomic.Bool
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
	info os.FileInfo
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
	a.recordedRevision = plan.sourceRevision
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
	a.processFailed.Store(false)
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
		lastWritten:  -1,
		groups:       map[int]copyGroupFile{},
		segmentBytes: map[int]int64{},
		generation:   generation,
	}
	// A prune can have unlinked this file before the old run's forget
	// acquired mu. Do not let an obsolete bit advance the new run's head.
	if startSegment >= 0 && (!a.assembled[startSegment] || !a.segmentFileReady(startSegment)) {
		a.assembled[startSegment] = false
		a.run.ready = make(chan struct{})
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

// copyGroupPlaylist is FFmpeg's own short playlist for the groups.
const copyGroupPlaylist = "groups.m3u8"

// plannedSegmentName is planned segment n's file name in an fMP4 session.
func plannedSegmentName(n int) string {
	return fmp4Groups.segmentName(n)
}

// watch scans the current run's groups until done closes, then once more for
// the groups FFmpeg wrote last. When the run stops assembling, it calls stop,
// since the rest of FFmpeg's output would be thrown away, and returns why.
func (a *copyGroupAssembler) watch(ctx context.Context, inputPath string, done <-chan struct{}, stop func()) error {
	a.mu.Lock()
	if a.run != nil {
		a.run.canceled = ctx.Done()
	}
	a.mu.Unlock()

	// Check more often until the first segment, for at most a second so
	// a stalled source does not make us poll rapidly for the whole wait.
	started := time.Now()
	starting := true
	ticker := time.NewTicker(copyGroupStartupScanInterval)
	defer ticker.Stop()
	var failed error
	scan := func(final bool) {
		if err := a.scan(ctx, inputPath, final); err != nil && failed == nil {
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
			if starting && (failed != nil || time.Since(started) >= time.Second || a.firstSegmentReady() == nil) {
				starting = false
				ticker.Reset(copyGroupScanInterval)
			}
		}
	}
}

// Check the process context during the final scan too. FFmpeg may have
// exited before a seek or shutdown cancels the remaining assembly.
func (a *copyGroupAssembler) stopRequested(run *copyGroupRun) bool {
	select {
	case <-run.canceled:
		a.stopped.Store(true)
	default:
	}
	return a.stopped.Load()
}

// scan reads the run's new groups and assembles every segment whose groups
// are all present. It returns the error that stops the run's assembly, once.
// The final scan, after FFmpeg exits, anchors a run whose groups never
// settled its first keyframe. Only watch reads the groups, and a replacement
// run waits for watch to finish. Keep the reads outside mu so requests for
// completed segments never wait for a backlog of later groups.
func (a *copyGroupAssembler) scan(ctx context.Context, inputPath string, final bool) error {
	a.mu.Lock()
	run := a.run
	a.mu.Unlock()
	if run == nil || run.broken.Load() {
		return nil
	}
	// FFmpeg publishes each group by rename. Reuse at most 16 MiB of
	// headers or whole groups in a scan. Keep no bytes between scans.
	const cacheLimit = 16 << 20
	cached := map[string][]byte{}
	cachedBytes := 0

	// A stopped run still reads groups until it is anchored: its first
	// groups may set the session's timeline (awaitTimeline).
	for !a.stopRequested(run) || !run.anchored {
		name := fmt.Sprintf("%s%06d%s", run.prefix, run.nextFile, a.format.ext)
		path := filepath.Join(a.dir, name)
		info, err := os.Stat(filepath.Clean(path))
		if err != nil {
			if final && !a.stopRequested(run) && !errors.Is(err, os.ErrNotExist) {
				return a.breakRun(run, name, err)
			}
			// The next group isn't written yet. FFmpeg renames each finished
			// group into place, so a present file is complete.
			break
		}
		// FFmpeg has now opened the input. It may have changed while the
		// previous process was stopping or this one was starting. Check
		// once per run, before mapping any groups onto the old timeline.
		if run.nextFile == 0 {
			run.file, err = a.plan.checkedFile(ctx, inputPath)
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return a.breakRun(run, name, err)
			}
		}
		if info.Size() > maxPlannedSegmentBytes {
			return a.breakRun(run, name, fmt.Errorf("%w: %d bytes", errPlannedSegmentTooLarge, info.Size()))
		}
		if !info.Mode().IsRegular() {
			return a.breakRun(run, name, errors.New("expected a regular keyframe group"))
		}
		group := copyGroupFile{path: path, info: info}
		data, ready, err := a.readGroupStart(run, &group, final)
		if err != nil {
			return a.breakRun(run, name, err)
		}
		if !ready {
			break
		}
		if len(cached) >= 64 || cachedBytes+cap(data) > cacheLimit {
			clear(cached)
			cachedBytes = 0
		}
		if data != nil && cap(data) <= cacheLimit {
			cached[path] = data
			cachedBytes += cap(data)
		}
		if err := a.acceptGroup(run, group, cached); err != nil {
			return err
		}
		run.nextFile++
	}
	if !final || run.anchored || len(run.pending) == 0 {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	last := run.pending[len(run.pending)-1].path
	if err := a.anchorLocked(run, true); err != nil {
		return a.breakRun(run, filepath.Base(last), err)
	}
	return a.assembleLocked(run, cached)
}

// A complete group with an invalid timestamp cannot be placed. A transient
// open or read failure can wait for the next scan while FFmpeg is running.
func (a *copyGroupAssembler) readGroupStart(run *copyGroupRun, group *copyGroupFile, final bool) (data []byte, ready bool, err error) {
	if _, ts := run.reader.(mpegtsGroupReader); ts && group.info.Size() > tsGroupPrefix {
		group.at, err = run.readTSStart(*group)
	} else {
		data, err = group.read(run.streamFMP4())
		if err == nil {
			group.at, err = run.reader.start(data)
			return data, err == nil, err
		}
	}
	if err == nil {
		return nil, true, nil
	}
	if errors.Is(err, errMPEGTS) {
		return nil, false, err
	}
	short := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
	if !a.stopRequested(run) && (final || short || errors.Is(err, errCopyGroupChanged)) {
		return nil, false, err
	}
	return nil, false, nil
}

// Publish complete segments before reading ahead. FFmpeg can already have
// hundreds of groups on disk by the time a scan catches up.
func (a *copyGroupAssembler) acceptGroup(run *copyGroupRun, group copyGroupFile, cached map[string][]byte) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.mapGroupLocked(run, group); err != nil {
		return a.breakRun(run, filepath.Base(group.path), err)
	}
	return a.assembleLocked(run, cached)
}

func (run *copyGroupRun) signalReady() {
	if run.ready != nil {
		close(run.ready)
		run.ready = nil
	}
}

// A read failure can flush a short last group with the expected timestamp.
// Remove only the segment containing that group, so recovery can retry it.
func (a *copyGroupAssembler) finishRun() {
	a.mu.Lock()
	defer a.mu.Unlock()
	run := a.run
	if run == nil {
		return
	}
	if n := run.lastWritten; a.processFailed.Load() && n >= 0 && n == a.plan.segmentOfKeyframe(run.lastKey) {
		a.assembled[n] = false
		_ = os.Remove(filepath.Join(a.dir, a.format.segmentName(n)))
	}
	run.signalReady()
}

// checkEnd runs after a clean process exit and the last group scan.
// A seek must also reach the last keyframe. Earlier groups may be pruned.
func (a *copyGroupAssembler) checkEnd() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	run := a.run
	if run == nil || a.stopped.Load() || run.lastKey+1 == len(a.plan.keyframes) {
		return nil
	}
	// Missing output alone says nothing about the file's index. Only
	// reject the Cues when FFmpeg confirms a clean end at the last
	// group we saw. An unreadable or lost group can be retried.
	reason := os.ErrNotExist
	if run.nextFile > 0 {
		last := fmt.Sprintf("\n%s%06d%s\n#EXT-X-ENDLIST", run.prefix, run.nextFile-1, a.format.ext)
		playlist, err := os.ReadFile(filepath.Join(a.dir, copyGroupPlaylist))
		if err == nil && bytes.HasSuffix(bytes.TrimSpace(playlist), []byte(last)) {
			reason = fmt.Errorf("%w: FFmpeg ended at keyframe %d of %d", errGroupsMismatchPlan, run.lastKey+1, len(a.plan.keyframes))
		}
	}
	name := fmt.Sprintf("%s%06d%s", run.prefix, run.nextFile, a.format.ext)
	return a.breakRun(run, name, reason)
}

// errGroupsMismatchPlan marks FFmpeg cutting where the plan doesn't. The plan
// comes from the file's Cues, which only a few sampled clusters vouch for
// (#2453), so Cues that leave out keyframes, or list ones that aren't, show
// up here.
var errGroupsMismatchPlan = errors.New("FFmpeg's keyframe groups don't match the keyframe playlist")

// maxPlannedSegmentBytes bounds a segment even when assembly can stream
// the media. Unusual box layouts can still require a whole group in memory.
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
// (plannedSegmentTooLarge). A plan rebuilt from its record knows a file
// version only after rechecking the index.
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

func (run *copyGroupRun) markBroken(err error) {
	if errors.Is(err, errGroupsMismatchPlan) || errors.Is(err, errPlannedSegmentTooLarge) || errors.Is(err, ErrKeyframePlanChanged) {
		run.disproven.Store(true)
	}
	run.broken.Store(true)
}

// breakRun stops a run's assembly at a group it can't place, and keeps later
// playbacks of the file off a plan when the error says to (rejectPlannedFile).
func (a *copyGroupAssembler) breakRun(run *copyGroupRun, group string, err error) error {
	run.markBroken(err)
	slog.Warn("keyframe playlist: can't place an FFmpeg keyframe group; this run stops assembling",
		"component", "playback", "group", group, "error", err)
	rejectPlannedFile(run.file, err)
	return fmt.Errorf("place keyframe group %s: %w", group, err)
}

func (a *copyGroupAssembler) mapGroupLocked(run *copyGroupRun, group copyGroupFile) error {
	// FFmpeg's output starts at zero (-start_at_zero): it subtracts the
	// source's start time, while the keyframe times are the container's.
	// The start is the earliest stream's, so it can be before the first
	// keyframe.
	group.at += a.plan.inputStart
	if !run.anchored {
		// Which keyframe the run starts at is known once the next groups
		// show how far apart they are, except when the run aims at keyframe 0,
		// which is the only keyframe it can legally start on.
		run.pending = append(run.pending, group)
		if len(run.pending) < 2 && a.plan.restartKeyframe(run.startSegment) > 0 {
			return nil
		}
		return a.anchorLocked(run, false)
	}
	return a.placeLocked(run, group)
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
	} else if obs := a.plan.observed; obs != nil && obs.Load().revision != a.recordedRevision {
		a.recordTimelineLocked()
	}
	run.shift = a.timeline - run.offset
	for _, g := range pending {
		if err := a.placeLocked(run, g); err != nil {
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
		return
	}
	if plan.observed != nil {
		a.recordedRevision = plan.observed.Load().revision
	}
}

// placeLocked maps an anchored run's group to the keyframe it starts at.
func (a *copyGroupAssembler) placeLocked(run *copyGroupRun, group copyGroupFile) error {
	keys := a.plan.keyframes
	source := group.at - run.offset
	i := sort.SearchFloat64s(keys, source)
	if i > 0 && (i == len(keys) || math.Abs(keys[i-1]-source) < math.Abs(keys[i]-source)) {
		i--
	}
	if i >= len(keys) || math.Abs(keys[i]-source) > groupTimeTolerance {
		return fmt.Errorf("%w: group at %.3fs matches no keyframe", errGroupsMismatchPlan, source)
	}
	if run.lastKey >= 0 && i != run.lastKey+1 {
		// FFmpeg cuts at every keyframe. Two groups within rounding
		// distance of the same cue would otherwise replace one another.
		return fmt.Errorf("%w: keyframe %d followed %d", errGroupsMismatchPlan, i, run.lastKey)
	}
	info := group.info
	n := a.plan.segmentOfKeyframe(i)
	run.segmentBytes[n] += info.Size()
	if run.segmentBytes[n] > maxPlannedSegmentBytes {
		return fmt.Errorf("%w: %d bytes", errPlannedSegmentTooLarge, run.segmentBytes[n])
	}
	run.groups[i] = group
	run.lastKey = i
	if info.ModTime().After(run.lastProducedAt) {
		run.lastProducedAt = info.ModTime()
	}
	return nil
}

// assembleLocked joins every segment the run has all the groups for. Only
// segments the run's groups fall in are considered. One already assembled
// is rebuilt if its file has gone, unless the pruner removed it during this
// run: then its groups are dropped, and a run restarted at it rebuilds it.
func (a *copyGroupAssembler) assembleLocked(run *copyGroupRun, cached map[string][]byte) error {
	for _, n := range slices.Sorted(maps.Keys(run.segmentBytes)) {
		if a.stopRequested(run) {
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
			if a.segmentFileReady(n) {
				a.dropGroupsLocked(run, n)
				continue
			}
			a.assembled[n] = false
		}
		first, end := a.plan.keyframeRange(n)
		if run.groups[first].path == "" || run.groups[end-1].path == "" {
			continue
		}
		files := make([]copyGroupFile, 0, end-first)
		for k := first; k < end; k++ {
			g, ok := run.groups[k]
			if !ok {
				break
			}
			files = append(files, g)
		}
		if len(files) != end-first {
			continue
		}
		name := a.format.segmentName(n)
		tmp := filepath.Join(a.dir, run.prefix+name+".tmp")
		err := a.writeSegmentTempLocked(run, tmp, files, cached)
		if a.run != run || a.stopRequested(run) || run.pruned[n] {
			if err == nil {
				_ = os.Remove(tmp)
			}
			if a.run != run || a.stopped.Load() {
				return nil
			}
			a.dropGroupsLocked(run, n)
			continue
		}
		if err == nil {
			if err = os.Rename(tmp, filepath.Join(a.dir, name)); err != nil {
				_ = os.Remove(tmp)
			}
		}
		if err != nil {
			slog.Warn("keyframe playlist: assemble segment", "component", "playback", "segment", n, "error", err)
			run.markBroken(err)
			rejectPlannedFile(run.file, err)
			return fmt.Errorf("assemble segment %d: %w", n, err)
		}
		a.dropGroupsLocked(run, n)
		a.assembled[n] = true
		run.lastWritten = n
		if n == run.startSegment && run.ready != nil {
			// If FFmpeg has already finished, validate the rest of its
			// groups before exposing a complete playlist with bad Cues.
			playlist, _ := os.ReadFile(filepath.Join(a.dir, copyGroupPlaylist))
			if !bytes.HasSuffix(bytes.TrimSpace(playlist), []byte("#EXT-X-ENDLIST")) {
				run.signalReady()
			}
		}
	}
	return nil
}

// dropGroupsBeforePlanLocked removes the run's groups for keyframes before
// the plan's first segment.
func (a *copyGroupAssembler) dropGroupsBeforePlanLocked(run *copyGroupRun) {
	delete(run.segmentBytes, -1)
	for k, g := range run.groups {
		if k < a.plan.firstKey[0] {
			_ = os.Remove(g.path)
			delete(run.groups, k)
		}
	}
}

// dropGroupsLocked removes the run's groups for segment n once it exists.
// An already assembled segment drops each group as it arrives. Walk only
// the pending groups so that a dense segment costs one pass in all.
func (a *copyGroupAssembler) dropGroupsLocked(run *copyGroupRun, n int) {
	delete(run.segmentBytes, n)
	first, end := a.plan.keyframeRange(n)
	for k, g := range run.groups {
		if k >= first && k < end {
			_ = os.Remove(g.path)
			delete(run.groups, k)
		}
	}
}

// Only the watcher reads these immutable groups. Keep progress and prune
// requests moving while the file is written. The caller rechecks the run
// and the pruner under mu before publishing the temporary file.
func (a *copyGroupAssembler) writeSegmentTempLocked(run *copyGroupRun, tmp string, files []copyGroupFile, cached map[string][]byte) error {
	a.mu.Unlock()
	defer a.mu.Lock()

	f, err := os.OpenFile(filepath.Clean(tmp), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644) //nolint:gosec // G302: a served segment, readable like the ones FFmpeg writes beside it.
	if err != nil {
		return err
	}
	joinErr := run.joinGroups(f, files, cached)
	if err := errors.Join(joinErr, f.Close()); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	// A rename can replace even the first group while a later one is
	// being copied. Check all their names before publishing the segment.
	for _, g := range files {
		if err := g.check(os.Stat(filepath.Clean(g.path))); err != nil {
			_ = os.Remove(tmp)
			return err
		}
	}
	return nil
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

// hasSegment reports whether planned segment n is assembled.
func (a *copyGroupAssembler) hasSegment(n int) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return n >= 0 && n < len(a.assembled) && a.assembled[n]
}

// segmentOnDisk verifies the assembled file is still servable. A prune
// or truncation can leave the assembled bit set on a missing segment.
func (a *copyGroupAssembler) segmentOnDisk(n int) bool {
	return a.hasSegment(n) && a.segmentFileReady(n)
}

// segmentFileReady applies the same file checks as OpenSegment.
func (a *copyGroupAssembler) segmentFileReady(n int) bool {
	info, err := os.Stat(filepath.Join(a.dir, a.format.segmentName(n)))
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

func (a *copyGroupAssembler) failed() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.processFailed.Load() || (a.run != nil && a.run.broken.Load())
}

// refused reports whether the planned playlist must be withheld: the plan
// can't serve the file, or the copy failed with nothing to play. A damaged file
// or a storage error partway leaves segments the player can still reach, and a
// request for a missing one restarts FFmpeg.
func (a *copyGroupAssembler) refused() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.run != nil && a.run.disproven.Load() {
		return true
	}
	failed := a.processFailed.Load() || (a.run != nil && a.run.broken.Load())
	return failed && !slices.Contains(a.assembled, true)
}

// firstSegmentReady is only a wakeup. A restart can replace the run before
// a waiter checks the manifest again.
func (a *copyGroupAssembler) firstSegmentReady() <-chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.run == nil {
		return nil
	}
	return a.run.ready
}

// progress reports the current run: the segment it started for, the highest
// segment assembled contiguously from there, whether assembly failed, and
// when its last group landed.
func (a *copyGroupAssembler) progress() (start, head int, broken bool, last time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.run == nil {
		return 0, -1, false, time.Time{}
	}
	start = a.run.startSegment
	head = a.run.head
	for n := head + 1; n < len(a.assembled) && a.assembled[n]; n++ {
		head = n
	}
	a.run.head = head
	return start, head, a.processFailed.Load() || a.run.broken.Load(), a.run.lastProducedAt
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
