package scanner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/mediaprobe"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/tonemap"
	"golang.org/x/sync/singleflight"
)

// NeedsCriticalProbeRepair reports whether playback-critical probe metadata is
// missing and the file should be reprobed before making playback decisions.
func NeedsCriticalProbeRepair(file *models.MediaFile) bool {
	if file == nil {
		return true
	}
	// Ebook/comic files (epub, pdf, cbz, cbr — including manga chapters, which
	// are BaseType "ebook") are read directly by the reader and never go through
	// the transcode/playback probe pipeline. ffprobe yields nothing useful for
	// them, so requiring probe metadata re-ran ffprobe on every detail/watch
	// load and never converged.
	if file.BaseType == "ebook" {
		return false
	}
	if file.HasLegacyAttachedPictureVideo() {
		return true
	}
	if strings.TrimSpace(file.ProbeSource) == "" || file.ProbeUpdatedAt == nil {
		return true
	}
	if file.Duration <= 0 {
		return true
	}
	// Legacy probes could turn malformed multi-day container timestamps into a
	// few seconds by treating ffprobe's seconds as microseconds. Reprobe the
	// narrow, physically implausible shape produced by that conversion.
	if needsLegacyDurationRepair(file) {
		return true
	}
	if strings.TrimSpace(file.Container) == "" {
		return true
	}
	hasVideo := strings.TrimSpace(file.CodecVideo) != "" || len(file.VideoTracks) > 0
	hasAudio := strings.TrimSpace(file.CodecAudio) != "" || len(file.AudioTracks) > 0
	if !hasVideo && !hasAudio {
		return true
	}
	if hasAudio && (strings.TrimSpace(file.CodecAudio) == "" || len(file.AudioTracks) == 0) {
		return true
	}
	if !hasVideo && hasAudio && !file.IsAudioOnly() {
		return true
	}
	// Video metadata is playback-critical only for files that actually carry a
	// video stream. Audio-only files (audiobooks, music) legitimately probe to
	// zero video tracks and an empty video codec/resolution; treating that as
	// "needs repair" re-ran ffprobe on every playback decision (applyProbeData
	// only populates video fields under a "video" stream), so an audio-only
	// file would never satisfy the check. The inverse is also valid: synthetic
	// clips and some test assets carry video with no audio stream. Demand each
	// stream family's fields only when that family is present.
	if hasVideo {
		if strings.TrimSpace(file.CodecVideo) == "" || strings.TrimSpace(file.Resolution) == "" || len(file.VideoTracks) == 0 {
			return true
		}
		if videoTracksMissingColorRange(file.VideoTracks) {
			return true
		}
		if videoTracksHaveLegacyDVProvenance(file.VideoTracks) {
			return true
		}
		if primaryVideoTrackMissingDecPicBuffering(file.VideoTracks) {
			return true
		}
	}
	if file.Chapters == nil {
		return true
	}
	return false
}

// chapterSourceEmbedded marks a chapter read from the file's container.
const chapterSourceEmbedded = "embedded"

// carryUnprobedChapters keeps chapters a reprobe cannot reproduce. The
// audiobook scanner synthesizes one chapter per part of a multipart book from
// the file name; those are not in the container, so playback's repair probe
// finds none and would otherwise erase the book's chapter list on first play.
// Chapters read from the container ("embedded") follow the reprobe.
func carryUnprobedChapters(previous []models.MediaChapter, next *models.MediaFile) {
	if len(next.Chapters) > 0 || len(previous) == 0 {
		return
	}
	for _, chapter := range previous {
		if chapter.Source == chapterSourceEmbedded {
			return
		}
	}
	next.Chapters = previous
}

// carryCheckedHDR10Plus keeps the primary track's recorded HDR10+ status and
// first-frame color range across playback's probe repair, which skips the
// frame read, when the reprobed stream is the one that was checked. The
// fields a repair fills in (a missing color range, legacy Dolby Vision
// provenance) don't count as a difference. Any other difference leaves the track unchecked for the HDR10+
// backfill.
func carryCheckedHDR10Plus(previous, next []models.VideoTrack) {
	if len(previous) == 0 || len(next) == 0 || previous[0].HDR10PlusUnchecked || !next[0].HDR10PlusUnchecked {
		return
	}
	checked := previous[0]
	if strings.TrimSpace(checked.ColorRange) == "" {
		checked.ColorRange = next[0].ColorRange
	}
	if videoTracksHaveLegacyDVProvenance([]models.VideoTrack{checked}) {
		checked.DVConfigPresent = next[0].DVConfigPresent
		checked.DVBLCompatIDPresent = next[0].DVBLCompatIDPresent
		checked.DVBLPresent = next[0].DVBLPresent
		checked.DVELPresent = next[0].DVELPresent
		checked.DVRPUPresent = next[0].DVRPUPresent
	}
	if tonemap.StreamSignatureForTrack(checked) != tonemap.StreamSignatureForTrack(next[0]) {
		return
	}
	next[0].HDR10PlusUnchecked = false
	next[0].HDR10Plus = previous[0].HDR10Plus
	next[0].FrameColorRange = previous[0].FrameColorRange
	if previous[0].HDR10Plus {
		next[0].VideoRangeType = mediaprobe.RangeTypeWithHDR10Plus(next[0])
	}
}

func sameProbeFileRevision(a, b *models.MediaFile) bool {
	if a == nil || b == nil {
		return false
	}
	if a.FilePath != b.FilePath || a.FileSize != b.FileSize || a.FileHash != b.FileHash {
		return false
	}
	if a.FileModifiedAt == nil || b.FileModifiedAt == nil {
		return a.FileModifiedAt == b.FileModifiedAt
	}
	return normalizeFileModifiedAt(*a.FileModifiedAt).Equal(normalizeFileModifiedAt(*b.FileModifiedAt))
}

// videoTracksHaveLegacyDVProvenance reports whether a Dolby Vision track was
// written by a probe generation that predates the DV provenance columns. Those
// rows decode to explicit false, which is indistinguishable from a genuine
// "the source really has no DV configuration record" — and the tone-map
// preflight needs the distinction, so the row is reprobed once.
func videoTracksHaveLegacyDVProvenance(tracks []models.VideoTrack) bool {
	for _, track := range tracks {
		isDV := track.DVProfile > 0 || strings.Contains(strings.ToLower(track.VideoRangeType), "dovi") ||
			strings.Contains(strings.ToLower(track.DolbyVision), "dolby")
		if isDV && track.DVProvenanceCurrent != nil && !*track.DVProvenanceCurrent {
			return true
		}
	}
	return false
}

// primaryVideoTrackMissingDecPicBuffering reports whether the primary video
// track is an HEVC stream whose declared picture buffer playback may need to
// admit it on a lower-level decoder, and the buffer was never read: the file
// was probed before the scanner read it, or storage failed the read. Parameter
// sets that were read but can't be used record 0, which settles the repair.
func primaryVideoTrackMissingDecPicBuffering(tracks []models.VideoTrack) bool {
	return len(tracks) > 0 && tracks[0].MaxDecPicBuffering == nil &&
		models.HEVCLevelNeedsDecPicBuffering(tracks[0].Codec, tracks[0].Level)
}

func videoTracksMissingColorRange(tracks []models.VideoTrack) bool {
	for _, track := range tracks {
		if strings.TrimSpace(track.ColorRange) == "" {
			return true
		}
	}
	return false
}

// copySafetyWriter persists a multi-PPS verdict. *FileRepository satisfies it;
// the indirection keeps the ensurer testable without a database.
//
// scanMtime is nil for a row that carries no file mtime: such a verdict is
// still recorded, and validated on size alone when it is read back. Refusing to
// write it would leave those rows permanently unverdicted, so every replica
// would rescan and re-invalidate the same sessions forever.
type copySafetyWriter interface {
	UpdateMultiplePPS(ctx context.Context, fileID int, multiplePPS bool, scanSize int64, scanMtime *time.Time) error
}

// playbackProbeFileRepository is the slice of *FileRepository the ensurer
// needs: re-read the row inside the repair flight, and persist the reprobe.
// The indirection keeps the coalescing tests off a live database.
type playbackProbeFileRepository interface {
	GetByID(ctx context.Context, id int) (*models.MediaFile, error)
	SaveProbeRepair(ctx context.Context, fileID int, build func(latest *models.MediaFile) (*models.MediaFile, bool)) (*models.MediaFile, error)
	MarkProbeFailed(ctx context.Context, fileID int, probedSize int64, probedMtime *time.Time) error
}

// PlaybackProbeEnsurer repairs missing playback-critical probe metadata on
// demand by running a local ffprobe and persisting the result.
type PlaybackProbeEnsurer struct {
	fileRepo playbackProbeFileRepository
	// ffprobePath and ffmpegPath are the binaries captured when the ensurer was
	// built. They are the fallback only: livePaths, once SetFFmpegPath has been
	// called, supersedes them so a changed playback.ffmpeg_path reaches probe
	// repair and the copy-safety scan without a server restart.
	ffprobePath string
	ffmpegPath  string
	livePaths   atomic.Pointer[probeBinaries]
	timeout     time.Duration
	// probeFile is the ffprobe entry point; nil means ProbeAudioFile for an
	// audio file and probeFileStreamsOnly otherwise, or their marked variants
	// for a row marked damaged (markedProbeLimits).
	// Tests substitute it to drive the coalescing behavior deterministically.
	probeFile func(context.Context, string, string) (*ProbeData, error)
	// probeRepair collapses concurrent repairs of the same source revision so a
	// burst of playback/detail requests spawns one ffprobe, not one each.
	probeRepair singleflight.Group
	// failedRepairs holds the file revisions that a repair in this process left
	// incomplete. A page does not wait for them again (EnsureProbeForPage).
	failedRepairs sync.Map // file ID -> failedRepair
	// probing holds the files whose probe has its slot.
	probing sync.Map // file ID -> struct{}
	// behindPages holds the files queued by repairBehindPage, which takes the
	// one behindPageSlot for each so playback keeps the other probe slots.
	behindPages    sync.Map // file ID -> struct{}
	behindPageSlot chan struct{}
	// probeSlots bounds how many distinct repairs may run ffprobe at once, so a
	// library-wide browse cannot fork an unbounded number of processes.
	probeSlots chan struct{}
	// copySafetyRepo persists multi-PPS verdicts. Normally the same
	// *FileRepository as fileRepo; tests substitute a double.
	copySafetyRepo copySafetyWriter
	// copySafety memoizes the multi-PPS bitstream scan per file for the life of
	// the process, in front of the persisted media_files verdict. Both layers
	// are validated against the file's current size and mtime.
	copySafety sync.Map // file ID -> copySafetyResult
	// copySafetyFlight collapses concurrent first scans of the same file so a
	// burst of playback/detail requests spawns one ffmpeg, not one each.
	copySafetyFlight singleflight.Group
}

type copySafetyResult struct {
	size  int64
	mtime *time.Time
	multi bool
	// persisted records whether this verdict reached the media_files row. A
	// verdict memoized with persisted=false is correct for this process but
	// invisible to every other replica, so a later lookup retries the write —
	// the write only, never the scan.
	persisted bool
}

// matches reports whether a memoized verdict still describes the given file.
func (r copySafetyResult) matches(file *models.MediaFile) bool {
	if r.size != file.FileSize {
		return false
	}
	if r.mtime == nil || file.FileModifiedAt == nil {
		// A verdict recorded without an mtime can only be trusted on size.
		return r.mtime == nil && file.FileModifiedAt == nil
	}
	return sameFileModifiedAt(r.mtime, *file.FileModifiedAt)
}

func NewPlaybackProbeEnsurer(fileRepo *FileRepository, ffprobePath, ffmpegPath string, timeout time.Duration) *PlaybackProbeEnsurer {
	e := &PlaybackProbeEnsurer{
		ffprobePath: ffprobePath,
		ffmpegPath:  ffmpegPath,
		timeout:     timeout,
		probeSlots:  make(chan struct{}, 4),

		behindPageSlot: make(chan struct{}, 1),
	}
	// Assign through a typed nil check so a nil *FileRepository keeps the
	// interfaces nil: the e.fileRepo == nil guard is the constructor's
	// contract, and a typed-nil interface would panic inside GetByID.
	if fileRepo != nil {
		e.fileRepo = fileRepo
		e.copySafetyRepo = fileRepo
	}
	return e
}

// probeBinaries is the pair of executables a probe run needs. They move
// together because both are derived from the single playback.ffmpeg_path
// setting.
type probeBinaries struct {
	ffprobePath string
	ffmpegPath  string
}

// SetFFmpegPath points probe repair and the copy-safety scan at a different
// FFmpeg install. Wiring it to the config watcher is what lets a changed
// playback.ffmpeg_path take effect without restarting the server. An in-flight
// probe keeps the binary it started with; the next one picks up the new path.
func (e *PlaybackProbeEnsurer) SetFFmpegPath(ffmpegPath string) {
	if e == nil {
		return
	}
	ffmpegPath = strings.TrimSpace(ffmpegPath)
	e.livePaths.Store(&probeBinaries{
		ffprobePath: FFprobePathFromFFmpeg(ffmpegPath),
		ffmpegPath:  ffmpegPath,
	})
}

// binaries returns the executables this probe run should use: the live
// configuration when one has been installed, otherwise the pair captured at
// construction.
func (e *PlaybackProbeEnsurer) binaries() probeBinaries {
	if e == nil {
		return probeBinaries{}
	}
	if live := e.livePaths.Load(); live != nil {
		return *live
	}
	return probeBinaries{ffprobePath: e.ffprobePath, ffmpegPath: e.ffmpegPath}
}

// Ensure repairs playback-critical probe metadata and resolves the H.264
// copy-safety verdict. Use it where a play is being prepared — the planner
// consumes the verdict to decide whether a video stream-copy is safe.
func (e *PlaybackProbeEnsurer) Ensure(ctx context.Context, file *models.MediaFile) (*models.MediaFile, error) {
	current, err := e.ensureProbeRepair(ctx, file)
	if err != nil || current == nil || e == nil {
		return current, err
	}

	// Copy-safety analysis is independent of critical probe repair: an
	// already-probed file still needs its multi-PPS verdict before the planner
	// can decide whether a video stream-copy is safe.
	return e.ensureCopySafety(ctx, current)
}

const (
	// pageProbeTimeout bounds how long a page waits for a probe. It is longer
	// than the 10 seconds a probe usually gets, so a page still shows what a
	// probe that used all of them saved.
	pageProbeTimeout = 12 * time.Second
	// behindPageTimeout bounds one repair's turn behind pages. It is longer
	// than a repair takes unless its probe cannot be killed.
	behindPageTimeout = 90 * time.Second
	// pageStatTimeout bounds how long a page waits to learn whether a file
	// marked damaged was replaced.
	pageStatTimeout = time.Second
)

// errProbeIncomplete reports a row that still lacks probe metadata.
var errProbeIncomplete = errors.New("the file's probe metadata is incomplete")

// errProbeSlotsBusy reports a repair that ran out of time after waiting for a
// probe slot. That says little about its file.
var errProbeSlotsBusy = errors.New("every probe slot was busy")

// failedRepair is what a repair that left its file incomplete leaves behind.
type failedRepair struct {
	revision  string // the row's fingerprint, or replacedOnDisk's
	slotsBusy bool   // the repair ended with errProbeSlotsBusy
}

// rememberFailedRepair records a repair that ended with err. Busy slots don't
// replace what an earlier probe of the same revision found out.
func (e *PlaybackProbeEnsurer) rememberFailedRepair(fileID int, revision string, err error) {
	failure := failedRepair{revision: revision, slotsBusy: errors.Is(err, errProbeSlotsBusy)}
	if !failure.slotsBusy {
		e.failedRepairs.Store(fileID, failure)
		return
	}
	stored, loaded := e.failedRepairs.LoadOrStore(fileID, failure)
	if loaded && stored != (failedRepair{revision: revision}) {
		e.failedRepairs.CompareAndSwap(fileID, stored, failure)
	}
}

// repairFailedBefore reports whether a page should not wait for another repair
// of this revision. After a repair that lacked a probe slot, it waits again as
// soon as one is free.
func (e *PlaybackProbeEnsurer) repairFailedBefore(fileID int, revision string) bool {
	stored, _ := e.failedRepairs.Load(fileID)
	last, ok := stored.(failedRepair)
	if !ok || last.revision != revision {
		return false
	}
	return !last.slotsBusy || len(e.probeSlots) == cap(e.probeSlots)
}

// EnsureProbeForPage is EnsureProbeOnly for a page someone is waiting for. It
// waits for a probe that may fill in the page's details, but not for one that
// already failed on the same file:
//
//   - A file marked damaged is not probed while its size and modification time
//     are the ones that were probed, as in a scan (probeRejectionStands).
//     Playback still probes it.
//   - A file that a repair in this process left incomplete, such as by running
//     into its deadline, is probed again behind the page. A probe that succeeds
//     shows on the next open. If the repair only lacked a probe slot, that lasts
//     while every slot is still busy.
//
// It returns the best row it has, with an error while that row is incomplete.
//
// Browse surfaces (item, episode and extra detail pages) stop here: they never
// consume the copy-safety verdict — VideoTrack.MultiplePPS is json:"-" and
// never reaches a client — so running the bitstream scan there was pure
// warm-up, and it is exactly what made first-time browsing slow on remote
// storage. The verdict is resolved when a play is actually being prepared.
func (e *PlaybackProbeEnsurer) EnsureProbeForPage(ctx context.Context, file *models.MediaFile) (*models.MediaFile, error) {
	if e == nil || file == nil || !NeedsCriticalProbeRepair(file) {
		return file, nil
	}
	waitCtx, cancel := context.WithTimeout(ctx, pageProbeTimeout)
	defer cancel()
	marked := markedDamaged(file)
	revision := tonemap.RevisionForFile(file).Fingerprint()
	if marked {
		replacement, replaced := replacedOnDisk(waitCtx, file)
		if !replaced {
			return file, errProbeIncomplete
		}
		revision = replacement
	}
	if e.repairFailedBefore(file.ID, revision) {
		e.repairBehindPage(ctx, file)
		return file, errProbeIncomplete
	}
	repaired, err := e.ensureProbeRepair(waitCtx, file)
	if err == nil && !NeedsCriticalProbeRepair(repaired) {
		return repaired, nil
	}
	// noteRepair does not record a marked file, nor a probe that never ends.
	if ctx.Err() == nil && (marked || waitCtx.Err() != nil) {
		if _, probing := e.probing.Load(file.ID); waitCtx.Err() != nil && !probing {
			err = errProbeSlotsBusy
		}
		e.rememberFailedRepair(file.ID, revision, err)
	}
	if err == nil {
		err = errProbeIncomplete
	}
	return repaired, err
}

// repairBehindPage probes file without holding up the page that asked. A file
// already waiting for its turn is not queued twice.
func (e *PlaybackProbeEnsurer) repairBehindPage(ctx context.Context, file *models.MediaFile) {
	if _, queued := e.behindPages.LoadOrStore(file.ID, struct{}{}); queued {
		return
	}
	go func() {
		defer e.behindPages.Delete(file.ID)
		e.behindPageSlot <- struct{}{}
		defer func() { <-e.behindPageSlot }()
		turnCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), behindPageTimeout)
		defer cancel()
		_, _ = e.ensureProbeRepair(turnCtx, file)
	}()
}

// noteRepair records whether a repair of current left its file incomplete, for
// EnsureProbeForPage. current is nil when the row needed no probe. A file marked
// damaged is left out: the file on disk decides whether a page waits for it.
func (e *PlaybackProbeEnsurer) noteRepair(current, repaired *models.MediaFile, err error) {
	if current == nil {
		return
	}
	if err != nil || repaired == nil {
		repaired = current
	}
	switch {
	case !NeedsCriticalProbeRepair(repaired):
		e.failedRepairs.Delete(repaired.ID)
	case !markedDamaged(repaired) && sameProbeFileRevision(current, repaired):
		e.rememberFailedRepair(repaired.ID, tonemap.RevisionForFile(repaired).Fingerprint(), err)
	}
}

func markedDamaged(file *models.MediaFile) bool {
	return file.ProbeFailedAt != nil && file.ProbeUpdatedAt == nil
}

// replacementOpens bounds the checks of replacedOnDisk that a hung mount can
// leave behind, each holding an OS thread.
var replacementOpens = fspath.NewOpenLimit(32)

// replacedOnDisk reports whether the file on disk is another than the one
// file's row describes, and which: a file replaced since its scan still has the
// old size and time in its row. Nodes can see one file's modification time at
// different precisions, down to the two seconds of FAT, so a smaller difference
// is not a replacement. Neither is a file that cannot be checked, because
// probing it would only wait on the same storage.
func replacedOnDisk(ctx context.Context, file *models.MediaFile) (revision string, replaced bool) {
	statCtx, cancel := context.WithTimeout(ctx, pageStatTimeout)
	defer cancel()
	info, err := replacementOpens.StatOpenContext(statCtx, file.FilePath)
	if err != nil || info.Size() == file.FileSize &&
		(file.FileModifiedAt == nil || info.ModTime().Sub(*file.FileModifiedAt).Abs() < 2*time.Second) {
		return "", false
	}
	return fmt.Sprintf("on disk: %d bytes, %d", info.Size(), info.ModTime().UnixNano()), true
}

// EnsureProbeOnly repairs playback-critical probe metadata and stops there,
// waiting for the probe each time. Playback and background work use it; a page
// uses EnsureProbeForPage.
func (e *PlaybackProbeEnsurer) EnsureProbeOnly(ctx context.Context, file *models.MediaFile) (*models.MediaFile, error) {
	return e.ensureProbeRepair(ctx, file)
}

// EnsureCopySafetyCached repairs playback-critical probe metadata and stamps
// the copy-safety verdict only when it is already known — from the process
// cache or from the verdict persisted on the media_files row. It never execs
// ffmpeg, so it never blocks a play or a watch page on a bitstream scan.
//
// An unknown verdict is left unknown: VideoTrack.MultiplePPS stays nil and
// VideoCopyUnsafe stays false, which the planner reads as "stream copy is
// allowed". The caller is expected to kick off ScanCopySafety asynchronously so
// the verdict reaches the row the download policy and the planner's strict web
// decoder check read.
func (e *PlaybackProbeEnsurer) EnsureCopySafetyCached(ctx context.Context, file *models.MediaFile) (*models.MediaFile, error) {
	current, err := e.ensureProbeRepair(ctx, file)
	if err != nil || current == nil || e == nil {
		return current, err
	}
	if !needsCopySafetyProbe(current) {
		return current, nil
	}
	if multi, ok := e.knownCopySafetyVerdict(current); ok {
		e.retryUnpersistedCopySafety(ctx, current)
		return fileWithMultiplePPS(current, multi), nil
	}
	return current, nil
}

// NeedsCopySafetyScan reports whether an asynchronous ScanCopySafety would do
// real work for this file: an H.264 video whose verdict is neither cached nor
// persisted, on a server that has an ffmpeg to scan with.
func (e *PlaybackProbeEnsurer) NeedsCopySafetyScan(file *models.MediaFile) bool {
	if e == nil || strings.TrimSpace(e.binaries().ffmpegPath) == "" || !needsCopySafetyProbe(file) {
		return false
	}
	_, known := e.knownCopySafetyVerdict(file)
	return !known
}

// ScanCopySafety runs the multi-PPS bitstream scan for a file whose verdict is
// unknown, persisting and memoizing the result. Concurrent callers for one file
// share a single scan, so a start, a replan and a watch-page load racing on the
// same file spawn one ffmpeg between them.
//
// The second return reports that the verdict is stale: the row moved to another
// generation of the file while the scan ran, so the answer is correct for bytes
// the server is no longer serving. It is not an error — nothing failed — but a
// caller must neither trust it nor act on it.
func (e *PlaybackProbeEnsurer) ScanCopySafety(ctx context.Context, file *models.MediaFile) (multi bool, stale bool, err error) {
	if e == nil || file == nil {
		return false, false, nil
	}
	ffmpegPath := strings.TrimSpace(e.binaries().ffmpegPath)
	if ffmpegPath == "" {
		return false, false, errCopySafetyScanUnavailable
	}
	return e.scanAndPersistCopySafety(ctx, file, ffmpegPath)
}

// KnownCopySafetyVerdict answers the copy-safety question for a file without
// ever running ffmpeg, from the process memo or from the persisted row, and
// re-attempts a write this process reached but never managed to store.
//
// It exists because "unknown" and "known but unpersisted" are different states
// that the media_files row cannot tell apart. A verdict whose write failed is
// authoritative on this replica and invisible everywhere else, so the race
// calls this to land that write on the row the replans read.
func (e *PlaybackProbeEnsurer) KnownCopySafetyVerdict(ctx context.Context, file *models.MediaFile) (bool, bool) {
	if e == nil || file == nil {
		return false, false
	}
	multi, known := e.knownCopySafetyVerdict(file)
	if !known {
		return false, false
	}
	e.retryUnpersistedCopySafety(ctx, file)
	return multi, true
}

var errCopySafetyScanUnavailable = errors.New("ffmpeg path not configured")

// knownCopySafetyVerdict answers the copy-safety question from memory or from
// the persisted row, never from ffmpeg. A persisted verdict is self-validating:
// it is only honored while the recorded size and mtime still describe the file,
// so a rewrite in place falls through to a rescan without any writer having to
// clear it. Promoting it into the process cache keeps later calls off the row.
func (e *PlaybackProbeEnsurer) knownCopySafetyVerdict(file *models.MediaFile) (bool, bool) {
	if e == nil || file == nil {
		return false, false
	}
	if entry, ok := e.memoizedCopySafety(file); ok {
		return entry.multi, true
	}
	if multi, ok := persistedCopySafetyVerdict(file); ok {
		// The row already holds it, so there is nothing left to write.
		e.storeCopySafety(file, multi, true)
		return multi, true
	}
	return false, false
}

func (e *PlaybackProbeEnsurer) ensureProbeRepair(ctx context.Context, file *models.MediaFile) (*models.MediaFile, error) {
	if file == nil || e == nil || e.fileRepo == nil {
		return file, nil
	}

	current := file
	// One snapshot per repair: the guard and the ffprobe run must see the same
	// binaries, or a SetFFmpegPath between them hands probeFile an empty path.
	ffprobePath := strings.TrimSpace(e.binaries().ffprobePath)
	if NeedsCriticalProbeRepair(file) && ffprobePath != "" {
		repaired, err := e.ensureCriticalProbe(ctx, file, ffprobePath)
		if err != nil {
			return file, err
		}
		current = repaired
	}

	return current, nil
}

// ensureCriticalProbe reprobes one source revision at a time, shared across
// every caller looking at the same bytes.
//
// The flight key is the tone-map source revision fingerprint rather than the
// file ID: a rewrite in place keeps the row ID and changes the bitstream, and a
// caller holding the replacement must not consume the old generation's probe.
// The work runs on a context detached from any single caller, so the leader
// walking away (a client that closed its connection) cannot poison the probe
// for the callers still waiting on it; each caller still honors its own
// cancellation while waiting. Inside the flight the row is re-read first, so a
// caller holding a stale snapshot of an already-repaired file spawns no ffprobe
// at all.
func (e *PlaybackProbeEnsurer) ensureCriticalProbe(ctx context.Context, file *models.MediaFile, ffprobePath string) (*models.MediaFile, error) {
	sharedCtx := context.WithoutCancel(ctx)
	revisionKey := tonemap.RevisionForFile(file).Fingerprint()
	resultCh := e.probeRepair.DoChan(revisionKey, func() (result any, err error) {
		var incomplete *models.MediaFile
		defer func() {
			repaired, _ := result.(*models.MediaFile)
			e.noteRepair(incomplete, repaired, err)
		}()
		lookupTimeout := e.timeout
		if lookupTimeout <= 0 {
			lookupTimeout = 5 * time.Second
		}
		lookupCtx, cancelLookup := context.WithTimeout(sharedCtx, lookupTimeout)
		current, err := e.fileRepo.GetByID(lookupCtx, file.ID)
		cancelLookup()
		if err != nil {
			return nil, err
		}
		if current == nil || !NeedsCriticalProbeRepair(current) {
			return current, nil
		}
		incomplete = current
		timeout := e.timeout
		if timeout <= 0 {
			timeout = 5 * time.Second
		}
		if reprobeMayScanPackets(current) && timeout < time.Minute {
			timeout = time.Minute
		}
		probeCtx, cancel := context.WithTimeout(sharedCtx, timeout)
		defer cancel()
		slotsBusy := false
		if e.probeSlots != nil {
			select {
			case e.probeSlots <- struct{}{}:
			default:
				slotsBusy = true
				select {
				case e.probeSlots <- struct{}{}:
				case <-probeCtx.Done():
					return nil, fmt.Errorf("%w: %w", errProbeSlotsBusy, probeCtx.Err())
				}
			}
			defer func() { <-e.probeSlots }()
		}
		e.probing.Store(current.ID, struct{}{})
		defer e.probing.Delete(current.ID)
		probeFile := e.probeFile
		if probeFile == nil {
			marked := current.ProbeFailedAt != nil
			switch audio := models.IsAudioBaseType(current.BaseType); {
			case audio && marked:
				probeFile = probeMarkedAudioFile
			case audio:
				probeFile = ProbeAudioFile
			case marked:
				probeFile = probeMarkedFileStreamsOnly
			default:
				probeFile = probeFileStreamsOnly
			}
		}
		probe, err := probeFile(probeCtx, ffprobePath, current.FilePath)
		if err != nil && IsProbeRejection(probeCtx, current.FilePath, err) {
			return e.recordProbeRejection(sharedCtx, current, err)
		}
		if err != nil && slotsBusy && probeCtx.Err() != nil {
			return nil, fmt.Errorf("%w: %w", errProbeSlotsBusy, err)
		}
		if err != nil || probe == nil {
			return nil, err
		}
		// The probe may have used all of probeCtx, its end read included;
		// the write it earned gets its own deadline. Reconcile against the
		// locked latest row so concurrent backfill writes survive and a
		// replaced file revision is never overwritten with a stale probe.
		writeCtx, cancelWrite := context.WithTimeout(sharedCtx, lookupTimeout)
		defer cancelWrite()
		return e.fileRepo.SaveProbeRepair(writeCtx, current.ID, func(latest *models.MediaFile) (*models.MediaFile, bool) {
			if latest == nil || !sameProbeFileRevision(current, latest) || !NeedsCriticalProbeRepair(latest) {
				return nil, false
			}
			updated := *latest
			applyProbeData(&updated, probe, "local")
			carryCheckedHDR10Plus(latest.VideoTracks, updated.VideoTracks)
			carryUnprobedChapters(latest.Chapters, &updated)
			return &updated, true
		})
	})
	select {
	case <-ctx.Done():
		return file, ctx.Err()
	case result := <-resultCh:
		if result.Err != nil {
			return file, result.Err
		}
		repaired, _ := result.Val.(*models.MediaFile)
		if repaired == nil {
			return file, nil
		}
		return repaired, nil
	}
}

// recordProbeRejection persists that ffprobe refused the file and returns the
// row as stored afterwards, so the planner can answer with a terminal that
// names the damaged file instead of one that suggests waiting for a scan. It
// covers rows written before probe failures were recorded, whose next scan
// would otherwise be the first to notice.
//
// The answer always comes from the row, never from the snapshot taken before
// ffprobe ran: a scan or another replica may have probed a replacement file in
// the meantime, in which case the conditional mark is skipped and the re-read
// returns that repaired metadata. When the mark or the re-read fails, the
// probe error is returned and the caller keeps the unmarked row, so playback
// answers with the retryable source_metadata_incomplete rather than claiming a
// damage the server could not confirm.
func (e *PlaybackProbeEnsurer) recordProbeRejection(ctx context.Context, current *models.MediaFile, probeErr error) (*models.MediaFile, error) {
	if current.ProbeUpdatedAt != nil {
		return nil, probeErr
	}
	slog.WarnContext(ctx, "playback probe repair: ffprobe rejected the file",
		"component", "scanner",
		"file_id", current.ID,
		"error", probeErr,
	)
	lookupTimeout := e.timeout
	if lookupTimeout <= 0 {
		lookupTimeout = 5 * time.Second
	}
	writeCtx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	if current.ProbeFailedAt == nil {
		if err := e.fileRepo.MarkProbeFailed(writeCtx, current.ID, current.FileSize, current.FileModifiedAt); err != nil {
			slog.WarnContext(ctx, "playback probe repair: recording probe failure failed",
				"component", "scanner",
				"file_id", current.ID,
				"error", err,
			)
			return nil, probeErr
		}
	}
	stored, err := e.fileRepo.GetByID(writeCtx, current.ID)
	if err != nil || stored == nil {
		return nil, probeErr
	}
	return stored, nil
}

// ensureCopySafety resolves the multi-PPS copy-safety flag for H.264 files at
// playback start and stamps it on an in-memory copy of the file. It answers
// from the process cache first, then from the verdict persisted on the
// media_files row, and only then runs the bitstream scan — so a restart no
// longer re-reads the opening seconds of every browsed H.264 file.
func (e *PlaybackProbeEnsurer) ensureCopySafety(ctx context.Context, file *models.MediaFile) (*models.MediaFile, error) {
	ffmpegPath := strings.TrimSpace(e.binaries().ffmpegPath)
	if !needsCopySafetyProbe(file) || ffmpegPath == "" {
		return file, nil
	}

	if multi, ok := e.knownCopySafetyVerdict(file); ok {
		e.retryUnpersistedCopySafety(ctx, file)
		return fileWithMultiplePPS(file, multi), nil
	}

	multi, stale, err := e.scanAndPersistCopySafety(ctx, file, ffmpegPath)
	if err != nil {
		// Unknown safety must not fail open to the video-copy path this probe is
		// intended to guard. Leave MultiplePPS unset and do not cache or persist
		// the result, so a later request retries the scan without misreporting
		// the cause.
		slog.WarnContext(ctx, "video copy-safety scan failed; disabling stream copy",
			"component", "scanner",
			"file_id", file.ID,
			"error", err,
		)
		return fileWithCopySafety(file, nil, true), nil
	}
	if stale {
		// The caller is holding a snapshot of a generation the row has moved
		// past. Its verdict describes bytes this file no longer contains, so it
		// is treated exactly like an unresolved scan rather than stamped on.
		slog.InfoContext(ctx, "video copy-safety verdict superseded before it could be recorded",
			"component", "scanner",
			"file_id", file.ID,
		)
		return fileWithCopySafety(file, nil, true), nil
	}

	return fileWithMultiplePPS(file, multi), nil
}

// copySafetyFlightKey identifies one generation of one file. The file ID alone
// is not enough: a rewrite in place keeps the row ID and changes the bytes, so a
// caller holding the replacement would otherwise join the flight scanning the
// old file and consume its verdict — condemning a copy-safe replacement, or
// worse, clearing the condemnation of a copy-unsafe one. Only callers that agree
// on the size and mtime are looking at the same bitstream, and therefore only
// they may share a scan.
//
// The mtime is normalized exactly as sameFileModifiedAt normalizes it, so two
// reads of the same generation that differ only in stored precision still share
// a flight. A row with no mtime gets a marker no timestamp can produce: it is a
// generation of its own, not a match for every other.
func copySafetyFlightKey(file *models.MediaFile) string {
	if file == nil {
		return ""
	}
	mtime := "none"
	if file.FileModifiedAt != nil {
		mtime = strconv.FormatInt(normalizeFileModifiedAt(*file.FileModifiedAt).UnixMicro(), 10)
	}
	return strconv.Itoa(file.ID) + ":" + strconv.FormatInt(file.FileSize, 10) + ":" + mtime
}

// scanAndPersistCopySafety runs the multi-PPS bitstream scan, persists the
// verdict, and memoizes it. Concurrent callers for the same file *generation*
// share one scan; a failed database write is logged and the scan result is still
// used, since it is correct for this request. The memo remembers that the write
// did not land, so the next lookup for the file retries it — see
// retryUnpersistedCopySafety.
//
// Everything the flight closure records — the persisted row and the process memo
// — is bound to the leader's own snapshot of the file, so a joiner never writes
// another generation's facts. The key is what keeps a joiner from *reading*
// them.
//
// A write refused as stale is neither memoized nor reported as a verdict: the
// row has moved to a generation this scan never read, and both the memo and any
// downstream notification would be facts about bytes nobody is serving.
func (e *PlaybackProbeEnsurer) scanAndPersistCopySafety(ctx context.Context, file *models.MediaFile, ffmpegPath string) (bool, bool, error) {
	fileID := file.ID
	filePath := file.FilePath
	fileSize := file.FileSize
	fileModifiedAt := file.FileModifiedAt

	outcome, err, _ := e.copySafetyFlight.Do(copySafetyFlightKey(file), func() (any, error) {
		timeout := e.timeout
		if timeout < 30*time.Second {
			timeout = 30 * time.Second
		}
		scanCtx, cancel := context.WithTimeout(ctx, timeout)
		multi, err := DetectMultiplePPSH264(scanCtx, ffmpegPath, filePath)
		cancel()
		if err != nil {
			return copySafetyOutcome{}, err
		}

		// With no writer there is nowhere for the verdict to land, so it is not
		// pending: nothing would ever clear the flag.
		persisted := true
		if e.copySafetyRepo != nil {
			if writeErr := e.copySafetyRepo.UpdateMultiplePPS(ctx, fileID, multi, fileSize, fileModifiedAt); writeErr != nil {
				if errors.Is(writeErr, ErrStaleCopySafetyScan) {
					slog.InfoContext(ctx, "discarding a video copy-safety verdict for a superseded generation of the file",
						"component", "scanner",
						"file_id", fileID,
					)
					return copySafetyOutcome{stale: true}, nil
				}
				persisted = false
				slog.WarnContext(ctx, "persisting video copy-safety verdict failed",
					"component", "scanner",
					"file_id", fileID,
					"error", writeErr,
				)
			}
		}
		e.storeCopySafety(file, multi, persisted)
		return copySafetyOutcome{multi: multi}, nil
	})
	if err != nil {
		return false, false, err
	}
	result, _ := outcome.(copySafetyOutcome)
	return result.multi, result.stale, nil
}

// copySafetyOutcome is what one shared scan produced, carried through the
// singleflight so joiners learn about a superseded write as well as the verdict.
type copySafetyOutcome struct {
	multi bool
	stale bool
}

// retryUnpersistedCopySafety re-attempts the media_files write for a verdict
// this process already reached but never managed to store. No ffmpeg runs: the
// memo holds the answer, so this is a bare UPDATE.
//
// Without the retry a single failed write is lost until the process restarts.
// The verdict stays correct here, but every other replica keeps rescanning the
// same file and keeps planning fresh sessions onto the copy route it condemns.
// The write shares scanAndPersistCopySafety's singleflight key — the same
// generation-scoped key, so a retry never joins a flight scanning a different
// generation of the row — and so a burst of playback requests for one file
// cannot stampede the row, while a retry racing a scan of its own generation
// simply joins it.
func (e *PlaybackProbeEnsurer) retryUnpersistedCopySafety(ctx context.Context, file *models.MediaFile) {
	if e == nil || file == nil || e.copySafetyRepo == nil {
		return
	}
	if entry, ok := e.memoizedCopySafety(file); !ok || entry.persisted {
		return
	}

	fileID := file.ID
	_, _, _ = e.copySafetyFlight.Do(copySafetyFlightKey(file), func() (any, error) {
		// Re-read inside the flight: a concurrent scan or retry may have landed
		// the write while this caller queued behind it.
		entry, ok := e.memoizedCopySafety(file)
		if !ok || entry.persisted {
			return copySafetyOutcome{multi: entry.multi}, nil
		}
		if err := e.copySafetyRepo.UpdateMultiplePPS(ctx, fileID, entry.multi, entry.size, entry.mtime); err != nil {
			if errors.Is(err, ErrStaleCopySafetyScan) {
				// The row has moved on. The memo stays — it is still the right
				// answer for the snapshot that produced it, and it can no longer
				// match a caller holding the current generation — but there is
				// nothing left to write, so this stops being a failure.
				slog.InfoContext(ctx, "video copy-safety verdict is no longer writable; the row holds another generation",
					"component", "scanner",
					"file_id", fileID,
				)
				return copySafetyOutcome{multi: entry.multi, stale: true}, nil
			}
			slog.WarnContext(ctx, "retrying the video copy-safety verdict write failed",
				"component", "scanner",
				"file_id", fileID,
				"error", err,
			)
			return copySafetyOutcome{multi: entry.multi}, nil
		}
		entry.persisted = true
		e.copySafety.Store(fileID, entry)
		return copySafetyOutcome{multi: entry.multi}, nil
	})
}

// memoizedCopySafety returns the process-cached verdict for file, but only
// while it still describes the file as it stands.
func (e *PlaybackProbeEnsurer) memoizedCopySafety(file *models.MediaFile) (copySafetyResult, bool) {
	cached, ok := e.copySafety.Load(file.ID)
	if !ok {
		return copySafetyResult{}, false
	}
	entry, ok := cached.(copySafetyResult)
	if !ok || !entry.matches(file) {
		return copySafetyResult{}, false
	}
	return entry, true
}

func (e *PlaybackProbeEnsurer) storeCopySafety(file *models.MediaFile, multi, persisted bool) {
	entry := copySafetyResult{size: file.FileSize, multi: multi, persisted: persisted}
	if file.FileModifiedAt != nil {
		mtime := *file.FileModifiedAt
		entry.mtime = &mtime
	}
	e.copySafety.Store(file.ID, entry)
}

// persistedCopySafetyVerdict returns the multi-PPS verdict stored on the
// media_files row, and whether it is still valid for the file as it stands.
// The rule lives on the model because playback reads the same columns from
// files this package never touches.
func persistedCopySafetyVerdict(file *models.MediaFile) (bool, bool) {
	return file.PersistedVideoCopyVerdict()
}

// fileWithMultiplePPS returns a shallow copy of file with the (runtime-only)
// MultiplePPS flag set on its first video track, without mutating the caller's
// file or its shared VideoTracks slice.
func fileWithMultiplePPS(file *models.MediaFile, multi bool) *models.MediaFile {
	value := multi
	return fileWithCopySafety(file, &value, multi)
}

func fileWithCopySafety(file *models.MediaFile, multiplePPS *bool, copyUnsafe bool) *models.MediaFile {
	updated := *file
	tracks := make([]models.VideoTrack, len(file.VideoTracks))
	copy(tracks, file.VideoTracks)
	tracks[0].MultiplePPS = multiplePPS
	tracks[0].VideoCopyUnsafe = copyUnsafe
	updated.VideoTracks = tracks
	return &updated
}

// needsCopySafetyProbe reports whether the file is an H.264 video whose
// multi-PPS copy-safety flag has not yet been computed.
func needsCopySafetyProbe(file *models.MediaFile) bool {
	return file.VideoCopySafetyUnknown()
}

// reprobeMayScanPackets reports whether reprobing this file is likely to hit
// ProbeFile's packet-scan fallback, which demuxes the entire file and cannot
// finish inside the default metadata-probe timeout.
func reprobeMayScanPackets(file *models.MediaFile) bool {
	if file == nil || len(file.VideoTracks) == 0 {
		return false
	}
	return file.Duration <= 0 ||
		models.VideoDurationImplausible(float64(file.Duration), file.FileSize, true)
}

// legacyProbeDurationFixTime marks the revision of the duration-validity rule
// in probe.go. Rows probed before it were judged by an older, weaker rule and
// are re-checked once under the current one. Rows probed after it are
// authoritative: their duration already passed the current rule, and
// re-flagging them would reprobe genuinely short clips on every playback
// decision forever.
//
// Bump this whenever videoDurationImplausible changes, or existing rows never
// re-converge on the improved rule. Last bumped when the implied-bitrate
// ceiling was added, which catches durations the absolute floor missed —
// a feature film probing as 61 seconds passed the old rule untouched.
var legacyProbeDurationFixTime = time.Date(2026, time.July, 26, 0, 0, 0, 0, time.UTC)

func needsLegacyDurationRepair(file *models.MediaFile) bool {
	if file == nil {
		return false
	}
	return legacyDurationRepairNeeded(file.Duration, file.FileSize, len(file.VideoTracks) > 0, file.ProbeUpdatedAt)
}

func legacyDurationRepairNeeded(duration int, sizeBytes int64, hasVideo bool, probeUpdatedAt *time.Time) bool {
	if !models.VideoDurationImplausible(float64(duration), sizeBytes, hasVideo) {
		return false
	}
	return probeUpdatedAt == nil || probeUpdatedAt.Before(legacyProbeDurationFixTime)
}
