package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/parttimeline"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/watchsync"
)

// multipartSeekPastEnd reports whether file, a copy of a video part, ends
// before position, so it cannot replace the copy that is playing there.
func multipartSeekPastEnd(file *models.MediaFile, position *float64) bool {
	return parttimeline.IsVideoPart(file) && position != nil && *position > 0 && *position >= float64(file.Duration)
}

// scheduleLengthToleranceSeconds is how far apart the lengths of two versions
// can be for either to fill the other's slot on a TV channel. Edition aliases
// allow the same difference.
const scheduleLengthToleranceSeconds = 5

// fillsSlotV3 reports whether candidate can stand in for base without moving
// where the program ends. Only a play that follows a schedule asks for it.
func fillsSlotV3(req playback.StartRequestV3, base, candidate *models.MediaFile) bool {
	if !req.FollowsSchedule() {
		return true
	}
	difference := candidate.Duration - base.Duration
	return base.Duration > 0 && candidate.Duration > 0 &&
		max(difference, -difference) <= scheduleLengthToleranceSeconds
}

// slotRankV3 orders versions for a play that follows a schedule: those that fill
// the slot, then the rest.
func slotRankV3(req playback.StartRequestV3, base, candidate *models.MediaFile) int {
	if candidate != nil && fillsSlotV3(req, base, candidate) {
		return 0
	}
	return 1
}

// startsPastEndV3 reports whether file is over at the position req starts at,
// for a start whose position another version may not reach: one inside a part,
// or one a schedule sets.
func startsPastEndV3(req playback.StartRequestV3, file *models.MediaFile) bool {
	if req.FollowsSchedule() && file.Duration > 0 && req.StartPosition != nil && *req.StartPosition >= float64(file.Duration) {
		return true
	}
	return multipartSeekPastEnd(file, req.StartPosition)
}

// itemFilesV3 returns every file of file's item, in every library. An episode's
// files share their series' content ID, so only the episode finds its parts.
func (h *PlaybackHandler) itemFilesV3(ctx context.Context, file *models.MediaFile) ([]*models.MediaFile, error) {
	if h == nil || h.FileVersionFetcher == nil {
		return nil, parttimeline.ErrIncomplete
	}
	if file.EpisodeID != "" {
		return h.FileVersionFetcher.GetByEpisodeID(ctx, file.EpisodeID)
	}
	return h.FileVersionFetcher.GetByContentID(ctx, file.ContentID)
}

// sessionKeepsMultipartProgressV3 reports whether a session that plays file for
// a client with features saves its progress. A part of a multipart video does
// only when the client lets the server place it (FeatureMultipartItemTimelineV3).
// Any other part does not, because the client that stitches its parts together
// (a multipart audiobook) reports the item position itself.
func sessionKeepsMultipartProgressV3(file *models.MediaFile, features []string) bool {
	if file == nil || file.PresentationPartTotal <= 1 {
		return true
	}
	return parttimeline.IsVideoPart(file) && playback.HasFeatureV3(features, playback.FeatureMultipartItemTimelineV3)
}

// startResumeV3 is where a start begins.
type startResumeV3 struct {
	file       *models.MediaFile
	audioIndex int
	position   *float64
	// holdUntil is the saved whole-item position this start could not resume
	// from, or zero (see playback.MultipartStartV3).
	holdUntil float64
}

// readsSavedPointV3 reports whether a start needs the profile's saved point:
// when it leaves start_position out, and when it names a position that can be the
// saved whole-item position. An older client sends that for a part. Any client
// can send it for a file whose other parts are gone, which keeps its part index
// or ends before it. A Watch Party names the room's position inside this file.
func readsSavedPointV3(req playback.StartRequestV3, file *models.MediaFile) bool {
	switch {
	case req.StartPosition == nil:
		return true
	case *req.StartPosition <= 0 || req.WatchPartyPreparation != nil:
		return false
	case file.PresentationPartTotal <= 1:
		return file.PresentationPartIndex > 0 || parttimeline.PastEnd(file, *req.StartPosition)
	}
	return parttimeline.IsVideoPart(file) && !playback.HasFeatureV3(req.ClientFeatures, playback.FeatureMultipartItemTimelineV3)
}

// applyStartResumeV3 answers where a start begins, given the profile's saved
// row for the item. It opens the part the saved point falls in. When it cannot,
// it starts the requested file from the beginning, never at a position that
// belongs to another part.
func (h *PlaybackHandler) applyStartResumeV3(r *http.Request, req playback.StartRequestV3, requested *models.MediaFile, audioIndex int, saved *userstore.WatchProgress) (startResumeV3, error) {
	start := startResumeV3{file: requested, audioIndex: audioIndex, position: req.StartPosition}
	implicit := req.StartPosition == nil
	saves := sessionKeepsMultipartProgressV3(requested, req.ClientFeatures)
	if implicit {
		// Watched stays set during a rewatch. A positive multipart position is
		// still a resume point for a client that understands the item clock.
		multipart := parttimeline.IsVideoPart(requested) || saved != nil && saved.FilePositionSeconds != nil
		if saved == nil || saved.PositionSeconds <= 0 || saved.Completed && (!saves || !multipart) {
			return start, nil
		}
	}
	if requested.PresentationPartTotal <= 1 {
		if saved != nil && saved.PositionSeconds > 0 {
			position, hold := parttimeline.LoneStart(requested, *saved, req.StartPosition)
			start.position, start.holdUntil = &position, hold
		}
		return start, nil
	}
	files, err := h.itemFilesV3(r.Context(), requested)
	if err != nil && !parttimeline.IsError(err) {
		// Starting over on a failed read could replace a valid bookmark as soon
		// as the next progress write succeeds.
		return start, playbackStoreOperationError()
	}
	var point parttimeline.Point
	if implicit {
		point, err = parttimeline.SavedPoint(files, requested, *saved)
	} else {
		var mapped bool
		point, mapped, err = parttimeline.StartPoint(files, requested, saved, *req.StartPosition)
		if err == nil && !mapped {
			return start, nil
		}
	}
	filter := requestAccessFilter(r)
	mayOpen := func(file *models.MediaFile) bool {
		// A pinned file pins its version for a client that lets the server place
		// the parts. For any other client it pins the one file.
		inPin := req.AllowsAlternateVersions() || saves && parttimeline.ContinuesVersion(file, requested)
		return inPin && catalog.FileAllowedByAccess(file, filter)
	}
	var target *models.MediaFile
	if err == nil {
		target, err = h.openablePartV3(r.Context(), files, requested, saved, point, mayOpen)
	}
	switch {
	case err == nil && target.ID == requested.ID:
		start.position = &point.Local
		return start, nil
	case err == nil:
		start.position = &point.Local
		start.file = h.ensurePlaybackProbe(r.Context(), target)
		start.audioIndex = remapAudioIndexV3(requested, start.file, audioIndex)
		return start, nil
	case !parttimeline.IsError(err):
		return start, err
	}
	slog.DebugContext(r.Context(), "protocol v3 multipart resume starts the part over", "component", "api", "file_id", requested.ID, "error", err)
	start.position = new(0.0)
	if implicit && saves {
		start.holdUntil = parttimeline.HoldFor(files, requested, *saved)
	}
	return start, nil
}

// openablePartV3 picks the file that plays point (parttimeline.Copy), passing
// over copies deleted since the last scan. requested passed its check already.
func (h *PlaybackHandler) openablePartV3(ctx context.Context, files []*models.MediaFile, requested *models.MediaFile, saved *userstore.WatchProgress, point parttimeline.Point, mayOpen func(*models.MediaFile) bool) (*models.MediaFile, error) {
	for {
		target, err := parttimeline.Copy(files, requested, saved, point, mayOpen)
		if err != nil || target.ID == requested.ID {
			return target, err
		}
		err = preflightPlaybackFile(ctx, target, h.MissingMarker, h.EventsHub)
		if err == nil {
			return target, nil
		}
		var preflight *playbackFilePreflightError
		if !errors.As(err, &preflight) || !preflight.notFound {
			return nil, playbackPreflightOperationError(err)
		}
		files = slices.DeleteFunc(slices.Clone(files), func(file *models.MediaFile) bool { return file == target })
	}
}

// holdUntilV3 is the saved position an attempt must pass before it saves.
func holdUntilV3(record *playback.AttemptRecordV3) float64 {
	if record == nil || record.NormalizedRequest.MultipartStart == nil {
		return 0
	}
	return record.NormalizedRequest.MultipartStart.HoldUntilSeconds
}

// releaseMultipartHold remembers that an attempt passed the point it protected,
// so it can rewind below it even after another session has saved.
func (h *PlaybackHandler) releaseMultipartHold(ctx context.Context, sessionID string) {
	store, ok := h.PlanStoreV3.(interface {
		ReleaseMultipartHold(ctx context.Context, sessionID string) error
	})
	if !ok {
		return
	}
	// The position is saved already. A client that hung up must not leave the
	// hold behind it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := store.ReleaseMultipartHold(ctx, sessionID); err != nil {
		slog.WarnContext(ctx, "failed to release a multipart resume hold", "component", "api", "session", sessionID, "error", err)
	}
}

// progressFrame is what a session's progress is saved as: the position on the
// saved item's timeline, that timeline's duration, the thresholds that judge
// it, and the file that played with the position inside it.
type progressFrame struct {
	position   float64
	duration   float64
	thresholds userstore.ProgressThresholds
	hints      userstore.VersionHints
}

// sessionProgressFrame is the frame for local, a position on the session's
// file. requested is the file the session asked for. A part of a multipart
// video is placed on its item's whole timeline, where only its last part can
// finish the item and that part's end credits count from where it starts.
//
// It fails with a parttimeline error when the part cannot be placed. The play
// is then not saved, since a position inside the part saved as the item's would
// resume the wrong part. Any other error means a read failed, which a stop that
// can be retried reports instead of finishing without its history.
func (h *PlaybackHandler) sessionProgressFrame(ctx context.Context, session *playback.Session, requested *models.MediaFile, local float64) (progressFrame, error) {
	if requested.PresentationPartTotal <= 1 {
		duration := float64(requested.Duration)
		return progressFrame{
			position: local, duration: duration, hints: userstore.HintsForFile(requested),
			thresholds: h.playbackThresholdsForFile(ctx, session, requested, duration),
		}, nil
	}
	playing, err := h.sessionPlayingFile(ctx, session, requested)
	if err != nil {
		return progressFrame{}, err
	}
	if !parttimeline.IsVideoPart(playing) {
		// Another kind's part (a multipart audiobook, whose client owns its
		// timeline) is never saved here, whatever the session decided.
		return progressFrame{}, parttimeline.ErrIncomplete
	}
	files, err := h.itemFilesV3(ctx, playing)
	if err != nil {
		return progressFrame{}, err
	}
	// A fallback can play a copy from another library. The requested library's
	// parts still place it, so one play keeps one timeline.
	timeline, err := parttimeline.New(files, requested)
	if err != nil || !parttimeline.SamePresentation(requested, playing) {
		if timeline, err = parttimeline.New(files, playing); err != nil {
			return progressFrame{}, err
		}
	}
	saved, err := timeline.Save(playing, local)
	if err != nil {
		return progressFrame{}, err
	}
	thresholds := saved.Thresholds(h.playbackThresholdsForFile(ctx, session, playing, float64(playing.Duration)))
	hints := userstore.HintsForFile(parttimeline.SavedFile(files, requested, playing, saved.Local))
	hints.FilePositionSeconds = &saved.Local
	return progressFrame{position: saved.Position, duration: saved.Duration, thresholds: thresholds, hints: hints}, nil
}

// sessionPlayingFile is the file whose clock session's position counts. The
// writers load the requested file, which keeps an alternate version's hints,
// but a resume can start a later part than the one requested, and a position on
// that part placed at the requested part's offset would save the wrong point.
func (h *PlaybackHandler) sessionPlayingFile(ctx context.Context, session *playback.Session, file *models.MediaFile) (*models.MediaFile, error) {
	if session == nil || session.MediaFileID <= 0 || session.MediaFileID == file.ID {
		return file, nil
	}
	if h.fileResolver == nil {
		return nil, parttimeline.ErrIncomplete
	}
	playing, err := h.fileResolver.GetByID(ctx, session.MediaFileID)
	if err != nil && !isPlaybackFileLookupMissing(err) {
		return nil, err
	}
	if err != nil || playing == nil {
		return nil, parttimeline.ErrIncomplete
	}
	return playing, nil
}

// sessionScrobbleEvent is the watch-provider event for session's current
// position on file, placed on the item's whole timeline like its saved
// progress. ok is false when the play has no item or no placeable timeline.
func (h *PlaybackHandler) sessionScrobbleEvent(ctx context.Context, session *playback.Session, file *models.MediaFile) (watchsync.ScrobbleEvent, bool) {
	targetID := playbackProgressTarget(file)
	if targetID == "" {
		return watchsync.ScrobbleEvent{}, false
	}
	position, duration := session.Position, float64(file.Duration)
	if file.PresentationPartTotal > 1 {
		frame, err := h.sessionProgressFrame(ctx, session, file, position)
		if err != nil {
			return watchsync.ScrobbleEvent{}, false
		}
		position, duration = frame.position, frame.duration
	}
	return h.scrobbleEventForSession(ctx, session, targetID, duration, position), true
}
