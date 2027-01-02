package playback

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/mediaprobe"
	"github.com/Silo-Server/silo-server/internal/playback/keyframes"
)

// copySegmentPlan is a copy-video session's complete segment list, worked out
// from the source's keyframe index before FFmpeg starts (#1466). The session
// serves it as a VOD playlist instead of FFmpeg's growing one, so a player
// never sees a partial playlist: Safari's native HLS can fall back to one and
// stop mid-stream.
//
// The segments come from keyframe groups FFmpeg cuts at every keyframe,
// joined by a copyGroupAssembler, so a restart can start FFmpeg anywhere and
// still produce the planned segments.
type copySegmentPlan struct {
	durations []float64
	// keyframes is the source's complete keyframe list, in seconds on the
	// container timeline.
	keyframes []float64
	// firstKey is each segment's first keyframe, as an index into keyframes.
	firstKey []int
	// inputStart is the source's start time, which FFmpeg's -start_at_zero
	// subtracts from every timestamp. It is the earliest stream's start, so
	// it can be before the first keyframe: audio that starts before the video.
	inputStart float64
	// timeline is the session's timeline offset once a run has set it
	// (copyGroupAssembler.timeline), kept with the plan so a rebuilt session
	// lines its segments up with the ones its player already has.
	timeline *float64
	// file is the source version the plan was made from, which a run whose
	// groups don't match the plan rejects (copyGroupAssembler.breakRun);
	// zero for a plan rebuilt from its record.
	file keyframes.Version
	// Local plans survive process restarts in the same output directory.
	// Keep the revision digest independent of the path and any relay URL.
	sourceRevision string
	// A metadata change can invalidate the revision without changing
	// the movie. Compare the file ID, size, mtime and sampled index bytes.
	sourceIdentity string
	// Copies of the plan share the most recently verified revision.
	observed   *atomic.Pointer[copyObservation]
	ffmpegPath string
	// resume marks a resume's plan (planCopySegments), whose timeline starts
	// at its origin. It can start at the first keyframe: audio that starts
	// before the video puts that keyframe past the source's start.
	resume bool
	// mpegts marks a plan whose segments are MPEG-TS, not fMP4: the container
	// the session's copy is packaged in when it was planned.
	mpegts bool
}

// loadKeyframeIndex reads a source's keyframe index; tests replace it.
var loadKeyframeIndex = keyframes.Load

// lookupCachedKeyframeIndex peeks the in-memory keyframe index cache without
// I/O; tests replace it.
var lookupCachedKeyframeIndex = keyframes.LookupCached

// lookupCachedCopyStart peeks the in-memory copyStartTimes cache without
// spawning ffprobe; tests replace it.
var lookupCachedCopyStart = lookupCachedInputStart

// probeInputStart returns the start time FFmpeg reads for a source; tests
// replace it. ffprobe opens the file with the same demuxer as FFmpeg, so its
// format start_time is the value -start_at_zero subtracts.
var probeInputStart = func(ctx context.Context, opts TranscodeOpts) (float64, error) {
	start, err := subtitleSourceStartTimeWithContainer(ctx, ResolveFFmpegPath(opts.FFmpegPath), opts.InputPath, opts.SourceContainer)
	if err != nil {
		return 0, fmt.Errorf("probe start time: %w", err)
	}
	return start.Seconds(), nil
}

// A file's start time is specific to the demuxer that read it. Keep one
// result per local source revision, with a bound independent of library size.
const maxCopyStartTimes = 256

type copyProbeVersion struct {
	path, revision string
	generation     uint64
}

type copyStartEntry struct {
	probe copyProbeVersion
	start float64
}

var copyStartTimes = struct {
	sync.Mutex
	entries map[keyframes.Version]copyStartEntry
}{entries: make(map[keyframes.Version]copyStartEntry)}

func copyProbe(opts TranscodeOpts) (copyProbeVersion, bool) {
	path, err := exec.LookPath(mediaprobe.FFprobePathFromFFmpeg(ResolveFFmpegPath(opts.FFmpegPath)))
	if err != nil {
		return copyProbeVersion{}, false
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return copyProbeVersion{}, false
	}
	revision, _, ok := fspath.FileRevision(nil, info)
	return copyProbeVersion{path, revision, hwProbeGeneration()}, ok
}

func copyRevision(revision string) string {
	if revision == "" {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(revision)))
}

func currentCopyRevision(ctx context.Context, path string) (string, error) {
	// A reconstruction can hold a session slot with no caller deadline.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	revision, err := fspath.CurrentFileRevision(ctx, path)
	if err != nil {
		return "", fmt.Errorf("%w: check copy source: %w", ErrKeyframePlanUnavailable, err)
	}
	return copyRevision(revision), nil
}

func checkCopySource(ctx context.Context, path, expected string) error {
	if expected == "" {
		return nil
	}
	revision, err := currentCopyRevision(ctx, path)
	if err != nil {
		return err
	}
	if revision != expected {
		return fmt.Errorf("%w: %w", ErrKeyframePlanChanged, errCopySourceChanged)
	}
	return nil
}

// lookupCachedInputStart returns the cached container start time for file
// without spawning ffprobe or re-stating the media file.
func lookupCachedInputStart(opts TranscodeOpts, file keyframes.Version) (float64, bool) {
	if file.Revision == "" || opts.InputPath != file.Path || fspath.IsRelayed(file.Path) {
		return 0, false
	}
	probe, cacheable := copyProbe(opts)
	if !cacheable {
		return 0, false
	}
	copyStartTimes.Lock()
	cached, hit := copyStartTimes.entries[file]
	copyStartTimes.Unlock()
	if !hit || cached.probe != probe {
		return 0, false
	}
	return cached.start, true
}

func plannedInputStart(ctx context.Context, opts TranscodeOpts, file keyframes.Version) (float64, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if file.Revision == "" || opts.InputPath != file.Path || fspath.IsRelayed(file.Path) {
		return probeInputStart(ctx, opts)
	}
	probe, cacheable := copyProbe(opts)
	copyStartTimes.Lock()
	cached, hit := copyStartTimes.entries[file]
	copyStartTimes.Unlock()
	hit = hit && cacheable && cached.probe == probe
	start := cached.start
	if !hit {
		var err error
		start, err = probeInputStart(ctx, opts)
		if err != nil {
			return 0, err
		}
	}
	// The path can change after the index read, even on a cache hit.
	if err := checkCopySource(ctx, file.Path, copyRevision(file.Revision)); err != nil {
		return 0, err
	}
	if !hit && cacheable {
		if current, valid := copyProbe(opts); valid && current == probe {
			copyStartTimes.Lock()
			if len(copyStartTimes.entries) >= maxCopyStartTimes {
				clear(copyStartTimes.entries)
			}
			copyStartTimes.entries[file] = copyStartEntry{probe, start}
			copyStartTimes.Unlock()
		}
	}
	return start, ctx.Err()
}

// planCopySegments returns the segment plan for a session, or nil when the
// session keeps FFmpeg's real playlist: the setting is off, the copy's
// container can't be planned (copyContainerPlannable), the stream starts past
// the beginning at a position no resolved copy seek anchor places on a
// keyframe, or the source has no complete keyframe index. An error reports a
// failed probe of the source's start or an interrupted keyframe read.
// Neither says whether the file can be planned.
//
// A resume starts at its resolved anchor (StreamOriginSeconds), which the
// player was already given as the stream's origin. Its plan starts at that
// keyframe and runs to the end, so the player gets a complete playlist from
// there instead of FFmpeg's growing one (#1466).
func planCopySegments(ctx context.Context, opts TranscodeOpts) (*copySegmentPlan, error) {
	if !opts.KeyframePlaylist ||
		!strings.EqualFold(opts.TargetCodecVideo, "copy") || !copyContainerPlannable(opts) ||
		(!resumesAtAnchor(opts) && (opts.SeekSeconds > 0 || opts.StartSegmentNumber > 0)) ||
		!CanGenerateSyntheticManifest(opts.TotalDuration, opts.SegmentDuration) {
		return nil, nil
	}
	return planFromKeyframeIndex(ctx, opts)
}

const (
	// plannedCopyWait is how long a start waits to learn whether its source
	// can be planned. An index usually reads in well under a second.
	plannedCopyWait = 5 * time.Second
	// maxPlannedCopyReads bounds the reads a stalled mount can hold, since a
	// blocked file system call outlives its context.
	maxPlannedCopyReads = 8
)

var (
	plannedCopyReads singleflight.Group
	plannedCopySlots = make(chan struct{}, maxPlannedCopyReads)
)

// PlannedCopySeconds is how long the planned playlist of a copy with opts
// would run, or 0 when it would serve none. An index that cannot be read, or
// not soon enough, counts as none.
func PlannedCopySeconds(ctx context.Context, opts TranscodeOpts) float64 {
	return plannedCopySeconds(ctx, opts, plannedCopyWait, planCopySegments)
}

func plannedCopySeconds(ctx context.Context, opts TranscodeOpts, wait time.Duration, plan func(context.Context, TranscodeOpts) (*copySegmentPlan, error)) float64 {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	key := fmt.Sprintf("%s\x00%s\x00%t\x00%g", opts.InputPath, opts.SourceVideoCodec, opts.CopyVideoMPEGTS, opts.TotalDuration)
	answer := plannedCopyReads.DoChan(key, func() (any, error) {
		select {
		case plannedCopySlots <- struct{}{}:
			defer func() { <-plannedCopySlots }()
		default:
			return 0.0, nil
		}
		// Shared by every start waiting on this source, so one leaving does
		// not end the read for the others.
		readCtx, cancelRead := context.WithTimeout(context.WithoutCancel(ctx), wait)
		defer cancelRead()
		planned, err := plan(readCtx, opts)
		if err != nil || planned == nil {
			return 0.0, nil
		}
		return planned.seconds(), nil
	})
	select {
	case result := <-answer:
		seconds, _ := result.Val.(float64)
		return seconds
	case <-ctx.Done():
		return 0
	}
}

// copyContainerPlannable reports whether a copy's packaging can be assembled
// from keyframe groups: fMP4, or MPEG-TS carrying H.264 or HEVC. An MPEG-2
// copy, which is always MPEG-TS, keeps FFmpeg's playlist. Which copies ask for
// a plan at all is the caller's choice (KeyframePlaylist).
func copyContainerPlannable(opts TranscodeOpts) bool {
	if copyVideoUsesFMP4(opts) {
		return true
	}
	switch normalizeCodecV3(opts.SourceVideoCodec) {
	case transcodeCodecH264, transcodeCodecHEVC:
		return true
	}
	return false
}

// resumesAtAnchor reports a session that starts past the beginning at a
// resolved copy seek anchor: a resume the planner can start at its origin.
func resumesAtAnchor(opts TranscodeOpts) bool {
	return opts.CopySeekAnchorResolved && opts.StreamOriginSeconds > 0
}

// resumeKeyframeTolerance is how far a resume's resolved origin may sit
// after the keyframe its plan starts at. The resolver reports the first
// packet FFmpeg emits, which can trail the keyframe's container time by the
// source's B-frame delay, never lead it.
const resumeKeyframeTolerance = 0.1

// resumeKeyframe returns the keyframe a resume's plan starts at: the one at
// or before its origin, on the source's timeline less the start
// -start_at_zero subtracts, within resumeKeyframeTolerance. A later keyframe
// closer to the origin is never it, since the origin can't lead its keyframe.
// When two keyframes fit, keyframes closer together than the B-frame delay,
// the origin doesn't say which one the stream starts at, so there is none.
func resumeKeyframe(keys []float64, origin, inputStart float64) (int, bool) {
	at := origin + inputStart
	i := sort.SearchFloat64s(keys, at+groupTimeTolerance) - 1
	if i < 0 || at-keys[i] > resumeKeyframeTolerance {
		return 0, false
	}
	if i > 0 && at-keys[i-1] <= resumeKeyframeTolerance {
		return 0, false
	}
	return i, true
}

// planFromKeyframeIndex plans a session's segments from its source's keyframe
// index. A failed read or probe leaves the decision open for the next try.
func planFromKeyframeIndex(ctx context.Context, opts TranscodeOpts) (*copySegmentPlan, error) {
	idx, err := loadKeyframeIndex(ctx, opts.InputPath)
	if err != nil {
		// The caller went away during the read, which says nothing about
		// the file: fail like a failed probe, so nothing is recorded.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if !errors.Is(err, keyframes.ErrNoIndex) {
			return nil, fmt.Errorf("%w: %w", errKeyframeIndexRead, err)
		}
		return nil, nil
	}
	if plannedSegmentTooLarge(idx.File) {
		return nil, nil
	}
	segmentSeconds := float64(opts.SegmentDuration)
	if segmentSeconds <= 0 {
		segmentSeconds = defaultSegmentDuration
	}
	// FFmpeg's last segment ends with the copied video, even when an audio
	// or subtitle track runs on: the container's duration can be longer.
	if idx.VideoEnd <= idx.Keyframes[len(idx.Keyframes)-1] {
		// The video's end is unknown, so the plan can't describe the last
		// segment.
		return nil, nil
	}
	// Without the start FFmpeg subtracts, its groups can't be placed.
	inputStart, err := plannedInputStart(ctx, opts, idx.File)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrKeyframePlanUnavailable, err)
	}
	if !copyVideoUsesFMP4(opts) && !mpegtsPlannable(idx.VideoEnd-inputStart) {
		return nil, nil
	}
	if inputStart > idx.Keyframes[0] {
		log.Printf("playback: session %s: input start %.3fs is after the first keyframe; using FFmpeg's playlist", opts.SessionID, inputStart)
		return nil, nil
	}
	// The plan keeps every keyframe, so the groups of a run that lands
	// before the resume keyframe still place; its segments start there.
	from, resume := 0, resumesAtAnchor(opts)
	if resume {
		var ok bool
		if from, ok = resumeKeyframe(idx.Keyframes, opts.StreamOriginSeconds, inputStart); !ok {
			log.Printf("playback: session %s: resume origin %.3fs is at no keyframe; using FFmpeg's playlist", opts.SessionID, opts.StreamOriginSeconds)
			return nil, nil
		}
	}
	firstKey := keyframes.PlanSegmentIndices(idx.Keyframes[from:], segmentSeconds)
	if len(firstKey) == 0 || len(firstKey) > maxSyntheticManifestSegments {
		return nil, nil
	}
	starts := make([]float64, len(firstKey))
	for i := range firstKey {
		firstKey[i] += from
		starts[i] = idx.Keyframes[firstKey[i]]
	}
	durations := keyframes.SegmentDurations(starts, idx.VideoEnd)
	revision := copyRevision(idx.File.Revision)
	return &copySegmentPlan{
		durations: durations, keyframes: idx.Keyframes, firstKey: firstKey, inputStart: inputStart,
		file: idx.File, sourceRevision: revision, sourceIdentity: copySourceIdentity(idx),
		observed: trackCopySource(revision), ffmpegPath: opts.FFmpegPath,
		resume: resume, mpegts: !copyVideoUsesFMP4(opts),
	}, nil
}

// copyPlanRecordFile keeps a session's planning decision in its output
// directory, which a session rebuilt from its recipe reuses.
const copyPlanRecordFile = "keyframe-plan.json"

type copyPlanRecord struct {
	Planned   bool      `json:"planned"`
	Durations []float64 `json:"durations,omitempty"`
	Keyframes []float64 `json:"keyframes,omitempty"`
	FirstKey  []int     `json:"first_key,omitempty"`
	// InputStart is required with a plan, so it isn't omitted when zero.
	InputStart *float64 `json:"input_start,omitempty"`
	Timeline   *float64 `json:"timeline,omitempty"`
	Resume     bool     `json:"resume,omitempty"`
	// Container is the segments' packaging: copyPlanContainerMPEGTS, or
	// empty for fMP4, which every record before MPEG-TS plans used.
	Container      string `json:"container,omitempty"`
	SourceRevision string `json:"source_revision,omitempty"`
	SourceIdentity string `json:"source_identity,omitempty"`
}

// copyPlanContainerMPEGTS is copyPlanRecord.Container for MPEG-TS segments.
const copyPlanContainerMPEGTS = "mpegts"

// resolveCopyPlan returns the plan a session serves. The first start decides
// and records the decision; a rebuilt session follows the record, so it
// serves the playlist its player already has. Deciding afresh could differ:
// a playback may have rejected the file's index since (keyframes.Reject).
//
// The record lives in the output directory, which a clean shutdown removes.
// A rebuilt session without one plans again from the index, which gives the
// same plan as the first start unless the file has been rejected. If that
// start had fallen back to FFmpeg's playlist, the rebuilt session may now
// plan: its planned segments are the ones FFmpeg cuts from the beginning, so
// the segments the player already fetched still match. The reverse, a
// planned session rebuilt onto FFmpeg's playlist, is what the record
// prevents.
//
// A resume's plan numbers and cuts segments from its origin, unlike FFmpeg's
// playlist, so neither can stand in for the other. Without a record, a
// rebuilt resume keeps FFmpeg's playlist only if neither the recipe nor
// the carried timeline identifies a plan. Otherwise it must recover the
// planned playlist or report that it could not be rebuilt.
//
// A record written before plans kept their keyframe groups holds only the
// segment durations. The session plans again from the index and
// keeps that plan if it gives the same durations, the playlist the player
// has; otherwise it fails with ErrKeyframePlanChanged, since no rebuild can
// serve that playlist.
func resolveCopyPlan(ctx context.Context, opts TranscodeOpts) (*copySegmentPlan, error) {
	if !opts.KeyframePlaylist || opts.OutputDir == "" {
		plan, err := planCopySegments(ctx, opts)
		if err != nil {
			log.Printf("playback: session %s: %v; using FFmpeg's playlist", opts.SessionID, err)
		}
		return plan, nil
	}
	resume := resumesAtAnchor(opts)
	// A rebuilt recipe, a moved resume or a carried timeline can each
	// establish that the player already holds the planned playlist.
	mustPlan := resume && opts.KeyframePlanResume || opts.Reconstructed && opts.KeyframePlanned || validPlanTimeline(opts.KeyframePlanTimeline)
	path := filepath.Join(opts.OutputDir, copyPlanRecordFile)
	if data, err := os.ReadFile(path); err == nil {
		var rec copyPlanRecord
		if err := json.Unmarshal(data, &rec); err == nil {
			if !rec.Planned {
				if mustPlan {
					return nil, fmt.Errorf("%w: its record says it kept FFmpeg's playlist", ErrKeyframePlanChanged)
				}
				return nil, nil
			}
			recorded := rec.plan()
			if plan := recorded; plan != nil {
				if wantMPEGTS := !copyVideoUsesFMP4(opts); plan.mpegts != wantMPEGTS {
					// The recipe packages the copy in the other container,
					// whose segments the recorded playlist doesn't name.
					return nil, fmt.Errorf("%w: its recorded segments are in another container", ErrKeyframePlanChanged)
				}
				if plan.sourceRevision != "" || fspath.IsRelayed(opts.InputPath) {
					plan.ffmpegPath = opts.FFmpegPath
					if err := plan.checkSource(ctx, opts.InputPath); err != nil {
						return nil, err
					}
					if plan.observed.Load().revision != rec.SourceRevision {
						if err := writeCopyPlanRecord(path, plan); err != nil {
							log.Printf("playback: update verified keyframe source for %s: %v", opts.SessionID, err)
						}
					}
					keepCarriedTimeline(path, plan, opts)
					return plan, nil
				}
			}
			if rec.durationsOnly() || recorded != nil {
				plan, err := migrateCopyPlanRecord(ctx, opts, path, rec)
				if plan != nil {
					keepCarriedTimeline(path, plan, opts)
				}
				return plan, err
			}
		}
		if mustPlan {
			return nil, fmt.Errorf("%w: its keyframe plan record is unreadable", ErrKeyframePlanChanged)
		}
		log.Printf("playback: session %s has an unreadable keyframe plan record; using FFmpeg's playlist", opts.SessionID)
		return nil, nil
	}

	if resume && opts.Reconstructed && !mustPlan {
		log.Printf("playback: rebuilt session %s resumes without a keyframe plan; using FFmpeg's playlist", opts.SessionID)
		return nil, nil
	}

	// Record the decision whatever the start's fate: StartTranscode launches
	// FFmpeg even if its caller has gone, and that session serves this
	// playlist.
	plan, err := planCopySegments(ctx, opts)
	if plan != nil && validPlanTimeline(opts.KeyframePlanTimeline) {
		// A session moved here keeps the timeline its player's segments
		// were written on.
		timeline := *opts.KeyframePlanTimeline
		plan.timeline = &timeline
	}
	if err != nil {
		// The source's start couldn't be probed (or the caller went away
		// during the probe or the keyframe read), which says nothing about
		// the file, so record nothing. A rebuilt session may have served the
		// planned playlist, which FFmpeg's can't stand in for: StartTranscode
		// abandons it, and the next rebuild plans. A first start serves
		// FFmpeg's playlist; a rebuild that plans then still matches the
		// player's segments, unless it is a resume, whose recipe then keeps
		// it off the plan.
		// A rebuild without a recorded plan can still use FFmpeg's
		// playlist if only the optional index is unavailable. Preserve
		// the existing retry on an inconclusive start-time probe.
		if mustPlan || (opts.Reconstructed && !errors.Is(err, errKeyframeIndexRead)) {
			return nil, err
		}
		log.Printf("playback: session %s: %v; using FFmpeg's playlist", opts.SessionID, err)
		return nil, nil
	}
	if plan == nil && mustPlan {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: the source's keyframe index gives no plan", ErrKeyframePlanChanged)
	}
	if err := writeCopyPlanRecord(path, plan); err != nil {
		// Without a record a rebuilt session can't promise the same
		// playlist, so don't serve a planned one.
		if mustPlan {
			return nil, fmt.Errorf("record keyframe plan: %w", err)
		}
		log.Printf("playback: record keyframe plan for %s: %v; using FFmpeg's playlist", opts.SessionID, err)
		return nil, nil
	}
	return plan, nil
}

// keepCarriedTimeline puts a recorded plan on the timeline a start carries
// (TranscodeOpts.KeyframePlanTimeline): a session moved back to a node that
// still has its directory, whose record may hold no timeline or another one.
// The record's segments were removed (removeInheritedSegments), so the
// timeline the player's segments use wins, and the record keeps it.
func keepCarriedTimeline(path string, plan *copySegmentPlan, opts TranscodeOpts) {
	if !validPlanTimeline(opts.KeyframePlanTimeline) || plan.timeline != nil && *plan.timeline == *opts.KeyframePlanTimeline {
		return
	}
	timeline := *opts.KeyframePlanTimeline
	plan.timeline = &timeline
	if err := writeCopyPlanRecord(path, plan); err != nil {
		log.Printf("playback: session %s: record the carried keyframe plan timeline: %v", opts.SessionID, err)
	}
}

// ErrKeyframePlanUnavailable leaves the plan undecided after a temporary
// source failure. Retrying the same request can succeed.
var ErrKeyframePlanUnavailable = errors.New("keyframe playlist temporarily unavailable")

var errKeyframeIndexRead = fmt.Errorf("%w: read keyframe index", ErrKeyframePlanUnavailable)

// ErrKeyframePlanChanged reports a rebuilt session whose recorded keyframe
// playlist can't be planned again; its player needs a new playback session.
var ErrKeyframePlanChanged = errors.New("keyframe playlist can't be rebuilt")

// migrateCopyPlanRecord checks unversioned records against the current
// index before attaching the current source revision. Never change a
// playlist the client already holds.
func migrateCopyPlanRecord(ctx context.Context, opts TranscodeOpts, path string, rec copyPlanRecord) (*copySegmentPlan, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// The previous implementation also planned copies packaged as MPEG-TS,
	// from durations alone, and served FFmpeg's own cuts. Such a record
	// can't vouch for the keyframe groups MPEG-TS plans are assembled from
	// now, so its session needs a new playback.
	if rec.durationsOnly() && !copyVideoUsesFMP4(opts) {
		return nil, fmt.Errorf("%w: its recorded playlist lists MPEG-TS segments", ErrKeyframePlanChanged)
	}
	plan, err := planFromKeyframeIndex(ctx, opts)
	if err != nil {
		// The record stays, so the next rebuild tries again.
		return nil, err
	}
	if plan == nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: the source's keyframe index gives no plan", ErrKeyframePlanChanged)
	}
	if !sameSegmentDurations(plan.durations, rec.Durations) {
		return nil, fmt.Errorf("%w: its %d recorded segments differ from the %d planned now",
			ErrKeyframePlanChanged, len(rec.Durations), len(plan.durations))
	}
	if rec.InputStart != nil {
		if !slices.Equal(plan.keyframes, rec.Keyframes) || !slices.Equal(plan.firstKey, rec.FirstKey) ||
			plan.inputStart != *rec.InputStart || plan.resume != rec.Resume {
			return nil, fmt.Errorf("%w: source timing no longer matches the recording", ErrKeyframePlanChanged)
		}
		plan.timeline = rec.Timeline
	}
	if err := writeCopyPlanRecord(path, plan); err != nil {
		// The plan is the recorded one, so serve it; the next rebuild
		// migrates again.
		log.Printf("playback: update keyframe plan record for %s: %v", opts.SessionID, err)
	}
	return plan, nil
}

// sameSegmentDurations reports whether two plans list the same segments.
func sameSegmentDurations(a, b []float64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if math.Abs(a[i]-b[i]) > 1e-6 {
			return false
		}
	}
	return true
}

func writeCopyPlanRecord(path string, plan *copySegmentPlan) error {
	rec := copyPlanRecord{Planned: plan != nil}
	if plan != nil {
		rec.SourceRevision = plan.sourceRevision
		rec.SourceIdentity = plan.sourceIdentity
		if plan.observed != nil {
			st := plan.observed.Load()
			rec.SourceRevision = st.revision
		}
		rec.Durations, rec.Keyframes, rec.FirstKey = plan.durations, plan.keyframes, plan.firstKey
		rec.InputStart, rec.Timeline, rec.Resume = &plan.inputStart, plan.timeline, plan.resume
		if plan.mpegts {
			rec.Container = copyPlanContainerMPEGTS
		}
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil { //nolint:gosec // G306: the plan record sits in the session's output directory, readable like its segments.
		return err
	}
	return os.Rename(tmp, path)
}

// durationsOnly reports a plan record from before plans kept their keyframe
// groups: durations and nothing else.
func (r copyPlanRecord) durationsOnly() bool {
	return len(r.Durations) > 0 && len(r.Keyframes) == 0 && len(r.FirstKey) == 0 && r.InputStart == nil
}

// plan rebuilds a recorded plan, or nil if the record is inconsistent.
func (r copyPlanRecord) plan() *copySegmentPlan {
	if len(r.Durations) == 0 || len(r.FirstKey) != len(r.Durations) || len(r.Keyframes) == 0 || r.InputStart == nil {
		return nil
	}
	for i, k := range r.FirstKey {
		if k < 0 || k >= len(r.Keyframes) || (i > 0 && k <= r.FirstKey[i-1]) {
			return nil
		}
		if d := r.Durations[i]; !(d > 0) || math.IsInf(d, 0) {
			return nil
		}
	}
	if r.Timeline != nil && !validPlanTimeline(r.Timeline) {
		return nil
	}
	if r.Container != "" && r.Container != copyPlanContainerMPEGTS {
		return nil
	}
	return &copySegmentPlan{
		durations: r.Durations, keyframes: r.Keyframes, firstKey: r.FirstKey,
		inputStart: *r.InputStart, sourceRevision: r.SourceRevision, sourceIdentity: r.SourceIdentity,
		observed: trackCopySource(r.SourceRevision),
		timeline: r.Timeline, resume: r.Resume, mpegts: r.Container == copyPlanContainerMPEGTS,
	}
}

// groupFormat is the container the plan's groups and segments are packaged
// in.
func (p *copySegmentPlan) groupFormat() copyGroupFormat {
	if p.mpegts {
		return mpegtsGroups
	}
	return fmp4Groups
}

// validPlanTimeline reports a timeline offset a plan can use.
func validPlanTimeline(t *float64) bool {
	return t != nil && !math.IsNaN(*t) && !math.IsInf(*t, 0)
}

// keyframeRange returns segment n's keyframes as [first, end) indices.
func (p *copySegmentPlan) keyframeRange(n int) (first, end int) {
	first = p.firstKey[n]
	end = len(p.keyframes)
	if n+1 < len(p.firstKey) {
		end = p.firstKey[n+1]
	}
	return first, end
}

// segmentOfKeyframe returns the segment holding keyframe k, or -1 for a
// keyframe before a resume's first segment.
func (p *copySegmentPlan) segmentOfKeyframe(k int) int {
	return sort.SearchInts(p.firstKey, k+1) - 1
}

// resumes reports a resume's plan (planCopySegments), whose timeline starts
// at its origin, whichever keyframe that is.
func (p *copySegmentPlan) resumes() bool {
	return p.resume
}

// restartSeekSeconds is the -ss that makes FFmpeg start at or before segment
// n's first keyframe: FFmpeg's Matroska seek lands on a keyframe at or before
// its target, so aim at the keyframe before. The seek counts from the file's
// start, which is at or before the first keyframe, so measuring from the
// first keyframe can only land earlier.
func (p *copySegmentPlan) restartSeekSeconds(n int) float64 {
	return max(p.keyframes[p.restartKeyframe(n)]-p.keyframes[0], 0)
}

// segmentAt returns the planned segment holding playlist time seconds; a
// time past the end is in the last segment.
func (p *copySegmentPlan) segmentAt(seconds float64) int {
	start := 0.0
	for n, d := range p.durations {
		if seconds < start+d {
			return n
		}
		start += d
	}
	return len(p.durations) - 1
}

// cueStart is where segment n starts on the clock a run's subtitle cues
// use: the source's, less the start -start_at_zero subtracts.
func (p *copySegmentPlan) cueStart(n int) float64 {
	n = min(max(n, 0), len(p.firstKey)-1)
	return p.keyframes[p.firstKey[n]] - p.inputStart
}

// restartKeyframe is the keyframe a run started for segment n aims its seek
// at: the one before the segment's first, or the first keyframe for a run
// from the start. FFmpeg's seek lands there or earlier, never later.
func (p *copySegmentPlan) restartKeyframe(n int) int {
	if n < 0 || n >= len(p.firstKey) {
		return 0
	}
	return max(p.firstKey[n]-1, 0)
}

// plannedWaitSegments is how far past the assembled head a missing segment
// is waited for instead of restarting FFmpeg at it. Stream copy runs many
// times faster than playback, so FFmpeg reaches these within moments.
const plannedWaitSegments = 10

// plannedSegmentRecoveryDecision handles a missing segment in a planned
// session. One the running FFmpeg is about to reach is waited for, and
// recorded as the player's position so the throttler doesn't hold FFmpeg
// back from it. Anything else restarts FFmpeg at that segment: segments
// match the playlist wherever FFmpeg starts.
func (s *TranscodeSession) plannedSegmentRecoveryDecision(segNum int, decision SegmentRecoveryDecision) SegmentRecoveryDecision {
	progress := decision.Progress
	switch {
	case segNum < 0 || segNum >= len(s.copyPlan.durations):
		// Not a segment of the playlist.
		decision.Wait = false
		decision.RestartOnTimeout = false
		decision.Reason = "planned_segment_out_of_range"
	case progress.Restarting:
		decision.Wait = true
		decision.WaitTimeout = activeSegmentWait
		decision.RestartOnTimeout = false
		decision.Reason = segmentReasonRestarting
	case s.copyGroups != nil && s.copyGroups.segmentOnDisk(segNum):
		// Assembled after the request found it missing, so the progress
		// read above already counts it: serve it rather than take it for
		// pruned. A player fetching several segments at once meets this.
		decision.Wait = true
		decision.WaitTimeout = activeSegmentWait
		decision.RestartOnTimeout = true
		decision.Reason = "planned_segment_assembled"
	// A missing segment at or behind the produced head was pruned: the
	// running FFmpeg has passed it and won't write it again.
	case progress.Running && segNum > progress.ProducedHead && segNum >= progress.StartSegmentNumber &&
		segNum <= progress.ProducedHead+plannedWaitSegments:
		s.notePlannedSegmentRequest(segNum)
		decision.Wait = true
		decision.WaitTimeout = activeSegmentWait
		decision.RestartOnTimeout = true
		decision.Reason = "planned_segment_near_head"
	default:
		decision.Wait = false
		decision.RestartOnTimeout = true
		decision.Reason = "planned_segment_restart"
	}
	return decision
}

// plannedRunCoversSince reports whether a planned session's FFmpeg was
// replaced after seenGeneration and the current one makes a restart for
// segNum unneeded: the segment is assembled, or the run is about to write it,
// as plannedSegmentRecoveryDecision waits for.
func (s *TranscodeSession) plannedRunCoversSince(segNum int, seenGeneration time.Time) bool {
	if s.copyPlan == nil || s.copyGroups == nil {
		return false
	}
	progress := s.plannedSegmentProgress()
	if progress.GenerationStartedAt.Equal(seenGeneration) {
		return false
	}
	if s.copyGroups.segmentOnDisk(segNum) {
		return true
	}
	// A missing segment at or behind the head was pruned after the run
	// passed it, and the run won't write it again.
	return progress.Running && segNum > progress.ProducedHead && segNum >= progress.StartSegmentNumber &&
		segNum <= progress.ProducedHead+plannedWaitSegments
}

// plannedSegmentRestartable reports whether segNum is a segment of a
// keyframe-planned copy's plan that some generation may still produce: its
// video request restarts FFmpeg there even after FFmpeg exited
// (plannedSegmentRecoveryDecision), unless the session is closing.
func (s *TranscodeSession) plannedSegmentRestartable(segNum int) bool {
	if s.copyPlan == nil || segNum < 0 || segNum >= len(s.copyPlan.durations) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.closing
}

// retentionFloor is the first segment the pruner keeps when the player has
// downloaded through downloadedThrough: enough planned media behind that
// segment, not counting it, to cover retentionSeconds. It counts as
// copyManifestDurationIndex.retentionFloor does for FFmpeg's playlist.
func (p *copySegmentPlan) retentionFloor(downloadedThrough, retentionSeconds int) int {
	floor := min(downloadedThrough, len(p.durations)-1)
	covered := 0.0
	for floor > 0 {
		floor--
		covered += p.durations[floor]
		if covered >= float64(retentionSeconds) {
			break
		}
	}
	return max(floor, 0)
}

// plannedSegmentProgress reports a planned session's progress from its
// assembled segments: the current run's start segment and the highest
// segment assembled contiguously from it.
func (s *TranscodeSession) plannedSegmentProgress() SegmentProgress {
	s.mu.Lock()
	progress := SegmentProgress{
		Running:              s.running,
		Restarting:           s.restarting != nil,
		SegmentDuration:      s.opts.SegmentDuration,
		LastRequestedSegment: s.lastRequestedSegment,
		LastCompletedSegment: s.lastCompletedSegment,
		Failed:               !s.running && s.waitErr != nil,
		GenerationStartedAt:  s.generationStartedAt,
		HasManifest:          true,
	}
	s.mu.Unlock()
	if progress.SegmentDuration <= 0 {
		progress.SegmentDuration = defaultSegmentDuration
	}
	progress.StartSegmentNumber, progress.ProducedHead, _, progress.LastProducedAt = s.copyGroups.progress()
	// The throttler reads output older than the current FFmpeg as left over
	// from an earlier one. The current run's last group is its output.
	progress.ManifestModTime = progress.LastProducedAt
	return progress
}

// plannedManifestWhenReady returns the planned playlist once the current
// run has assembled its first segments, the readiness FFmpeg's own playlist
// gives other sessions, with the same errors while it isn't.
func (s *TranscodeSession) plannedManifestWhenReady() ([]byte, error) {
	s.mu.Lock()
	opts, running, restarting, waitErr := s.opts, s.running, s.restarting != nil, s.waitErr
	stderr := ""
	if s.stderr != nil {
		stderr = truncateStderr(s.stderr.String())
	}
	s.mu.Unlock()

	// A playable prefix cannot vouch for a plan the assembler has since
	// rejected. Wait for the monitor to report the failure.
	start, head, _, _ := s.copyGroups.progress()
	if !s.copyGroups.refused() && head >= min(start+startupSegmentRequirement(opts)-1, len(s.copyPlan.durations)-1) &&
		s.copyGroups.firstSegmentReady() == nil && s.copyGroups.segmentFileReady(start) {
		return s.copyPlan.manifest(opts, "", "")
	}
	if !running && !restarting && waitErr != nil {
		if stderr != "" {
			return nil, fmt.Errorf("%w: %w (stderr: %s)", ErrTranscodeFailed, waitErr, stderr)
		}
		return nil, fmt.Errorf("%w: %w", ErrTranscodeFailed, waitErr)
	}
	return nil, ErrManifestNotReady
}

// audioRecipeKey identifies the audio bytes a run emits. Segments assembled
// from another audio recipe can't be served with this one.
func audioRecipeKey(opts TranscodeOpts) string {
	return fmt.Sprintf("%d/%d/%s/%d/%d", opts.AudioTrackIndex, opts.SourceAudioChannels,
		strings.ToLower(opts.TargetCodecAudio), opts.TargetAudioChannels, opts.TargetAudioBitrateKbps)
}

// KeyframePlanTimeline returns a planned session's timeline once a run has
// set it (TranscodeOpts.KeyframePlanTimeline), or nil.
func (s *TranscodeSession) KeyframePlanTimeline() *float64 {
	if s.copyGroups == nil {
		return nil
	}
	timeline, ok := s.copyGroups.timelineOffset()
	if !ok {
		return nil
	}
	return &timeline
}

// KeyframePlanSeconds returns how long a planned session's playlist runs, or
// 0 when it keeps FFmpeg's.
func (s *TranscodeSession) KeyframePlanSeconds() float64 {
	if s.copyPlan == nil {
		return 0
	}
	return s.copyPlan.seconds()
}

// seconds is how long the plan's playlist runs.
func (p *copySegmentPlan) seconds() float64 {
	var total float64
	for _, d := range p.durations {
		total += d
	}
	return total
}

// notePlannedSegmentRequest records a request for planned segment segNum,
// which FFmpeg hasn't reached, as the player's position, so the throttler
// lets FFmpeg run on to it rather than hold the request until it times out.
func (s *TranscodeSession) notePlannedSegmentRequest(segNum int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if segNum > s.lastRequestedSegment {
		s.lastRequestedSegment = segNum
	}
}

// manifest returns the plan as a complete VOD playlist for the session's
// segment files, in the same shape as GenerateFullManifest and with its error.
func (p *copySegmentPlan) manifest(opts TranscodeOpts, segPrefix, rawQuery string) ([]byte, error) {
	queryDefinition, suffix, queryVersion, err := syntheticManifestQuery(len(p.durations), rawQuery, opts.HLSVariableSubstitution)
	if err != nil {
		return nil, err
	}
	segExt := hlsSegmentExtension(opts)
	fmp4 := videoUsesFMP4(opts)
	hlsVersion := 3
	if fmp4 {
		hlsVersion = 7
	}
	hlsVersion = max(hlsVersion, queryVersion)

	// EXT-X-TARGETDURATION must cover every segment's rounded duration. A
	// keyframe gap longer than the segment length makes a longer segment.
	target := 1
	for _, d := range p.durations {
		target = max(target, int(math.Round(d)))
	}

	var buf bytes.Buffer
	buf.Grow(len(p.durations) * (manifestSegmentBytes + len(suffix)))
	buf.WriteString("#EXTM3U\n")
	fmt.Fprintf(&buf, "#EXT-X-VERSION:%d\n", hlsVersion)
	buf.WriteString(queryDefinition)
	fmt.Fprintf(&buf, "#EXT-X-TARGETDURATION:%d\n", target)
	buf.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")
	buf.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	if fmp4 {
		fmt.Fprintf(&buf, "#EXT-X-MAP:URI=\"%sinit.mp4%s\"\n", segPrefix, suffix)
	}
	for i, d := range p.durations {
		fmt.Fprintf(&buf, "#EXTINF:%.6f,\n", d)
		fmt.Fprintf(&buf, "%sseg_%05d%s%s\n", segPrefix, i, segExt, suffix)
	}
	buf.WriteString("#EXT-X-ENDLIST\n")
	return buf.Bytes(), nil
}
