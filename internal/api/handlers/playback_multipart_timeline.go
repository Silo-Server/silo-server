package handlers

import (
	"context"
	"errors"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/watchsync"
)

// A multipart presentation (a movie's CD1/CD2, an episode's part1/part2) is
// one item whose files each play on their own clock. Its progress row is the
// item's, so a part's position is saved on the item's whole timeline: the
// durations of the earlier parts plus the position inside this part. The
// catalog uses the same arithmetic over the versions visible to a viewer.
// That set can differ from the versions in the playing file's library.

var (
	errMultipartIncomplete = errors.New("multipart sequence incomplete")
	errMultipartDuration   = errors.New("part duration unavailable")
)

// isMultipartVideoV3 reports whether file is a part of a multipart movie or a
// split episode: the presentations whose clients may save progress on the
// item's whole timeline (FeatureMultipartItemTimelineV3).
func isMultipartVideoV3(file *models.MediaFile) bool {
	if file == nil || file.PresentationPartTotal <= 1 {
		return false
	}
	return file.PresentationKind == "multipart_movie" || file.PresentationKind == "split_episode"
}

// A shorter alternate cannot carry a seek already past its end.
func multipartSeekPastEnd(file *models.MediaFile, position *float64) bool {
	return isMultipartVideoV3(file) && position != nil && *position > 0 && *position >= float64(file.Duration)
}

// multipartPartV3 is one part of a presentation: the file that represents it
// and the longest duration in the library. A shorter preferred version
// cannot serve a saved position beyond its end.
type multipartPartV3 struct {
	file     *models.MediaFile
	longest  *models.MediaFile // longest version the viewer can play
	duration float64
}

// multipartPartsV3 is file's presentation in part order. Its files are those
// of the same episode (a split episode) or item, in the same media folder,
// edition, presentation group, and part count, and still present. A part's
// duration is the longest of those versions whatever access allows, so the
// saved position and resume, which run under different access filters, place
// every part at the same offset. A part is represented by file itself, else
// a version access allows (preferPartFileV3), so a second version neither
// shifts the parts nor counts as a missing one. It fails when a part has no such file
// or no known duration, because a guessed timeline would seek into, or save
// against, the wrong part.
func (h *PlaybackHandler) multipartPartsV3(ctx context.Context, file *models.MediaFile, access catalog.AccessFilter) ([]multipartPartV3, error) {
	if h == nil || h.FileVersionFetcher == nil || file == nil || file.PresentationPartTotal <= 1 {
		return nil, errMultipartIncomplete
	}
	var (
		siblings []*models.MediaFile
		err      error
	)
	// An episode's files share their series' content ID, so a split
	// episode's parts are only found by its episode.
	if file.EpisodeID != "" {
		siblings, err = h.FileVersionFetcher.GetByEpisodeID(ctx, file.EpisodeID)
	} else {
		siblings, err = h.FileVersionFetcher.GetByContentID(ctx, file.ContentID)
	}
	if err != nil {
		return nil, err
	}
	total := file.PresentationPartTotal
	if file.PresentationPartIndex < 1 || file.PresentationPartIndex > total {
		return nil, errMultipartIncomplete
	}
	parts := make([]multipartPartV3, total)
	for _, candidate := range append(siblings, file) {
		// The requested file has already passed the access check. Keep the
		// timeline inside that same media folder; a content ID may be
		// shared by copies in several libraries, and an unscoped part
		// could move playback onto a folder the viewer cannot access.
		if candidate == nil || candidate.MediaFolderID != file.MediaFolderID || candidate.EditionKey != file.EditionKey ||
			candidate.PresentationGroupKey != file.PresentationGroupKey || candidate.PresentationPartTotal != total ||
			candidate.PresentationPartIndex < 1 || candidate.PresentationPartIndex > total ||
			candidate.MissingSince != nil {
			continue
		}
		part := &parts[candidate.PresentationPartIndex-1]
		part.duration = max(part.duration, float64(candidate.Duration))
		if candidate != file && !catalog.FileAllowedByAccess(candidate, access) {
			continue
		}
		part.considerVersion(candidate, file)
	}
	for _, part := range parts {
		if part.file == nil {
			return nil, errMultipartIncomplete
		}
		if part.duration <= 0 {
			return nil, errMultipartDuration
		}
	}
	return parts, nil
}

// Keep a playable fallback for a seek beyond the preferred copy's end.
func (part *multipartPartV3) considerVersion(candidate, requested *models.MediaFile) {
	if part.longest == nil || candidate.Duration > part.longest.Duration ||
		candidate.Duration == part.longest.Duration && candidate.ID < part.longest.ID {
		part.longest = candidate
	}
	if part.file == nil || candidate == requested || part.file != requested && preferPartFileV3(candidate, part.file) {
		part.file = candidate
	}
}

// preferPartFileV3 reports whether candidate represents its part better than
// current: a version with a known duration, which a resume can seek into, then
// the lowest file ID.
func preferPartFileV3(candidate, current *models.MediaFile) bool {
	if (candidate.Duration > 0) != (current.Duration > 0) {
		return candidate.Duration > 0
	}
	return candidate.ID < current.ID
}

// multipartPlacementV3 is where one part sits on its item's whole timeline.
type multipartPlacementV3 struct {
	offset float64 // the earlier parts' durations
	length float64 // this part's duration
	total  float64 // every part's duration
	last   bool
}

func placeMultipartPartV3(parts []multipartPartV3, file *models.MediaFile) multipartPlacementV3 {
	var placement multipartPlacementV3
	for i, part := range parts {
		if i+1 < file.PresentationPartIndex {
			placement.offset += part.duration
		}
		placement.total += part.duration
	}
	placement.length = parts[file.PresentationPartIndex-1].duration
	placement.last = file.PresentationPartIndex == len(parts)
	return placement
}

// itemPosition is local, a position inside the part, on the whole timeline.
func (p multipartPlacementV3) itemPosition(local float64, fileDuration int) float64 {
	// A shorter version still reaches the part boundary at its own end.
	if fileDuration > 0 && local >= float64(fileDuration) {
		return p.offset + p.length
	}
	return p.offset + min(max(local, 0), p.length)
}

// sessionKeepsMultipartProgressV3 reports whether a session that plays file
// for a client with features saves its progress. A part of a multipart video
// does only when the client reads saved positions on the whole item (see
// FeatureMultipartItemTimelineV3); any other part does not, because the
// client that stitches its parts into one timeline (a multipart audiobook)
// reports the item position through the sync and progress surface instead.
func sessionKeepsMultipartProgressV3(file *models.MediaFile, features []string) bool {
	if file == nil || file.PresentationPartTotal <= 1 {
		return true
	}
	return isMultipartVideoV3(file) && playback.HasFeatureV3(features, playback.FeatureMultipartItemTimelineV3)
}

// progressFrame is what a session's progress is saved as: the position on
// the saved item's timeline, that timeline's duration, and the thresholds
// that judge it.
type progressFrame struct {
	position   float64
	duration   float64
	thresholds userstore.ProgressThresholds
}

// sessionProgressFrame is the frame for local, a position on the session's
// file. A part of a multipart presentation is placed on its item's whole
// timeline, where only its last part can finish the item and that part's end
// credits count from where it starts. ok is false when the part's timeline
// cannot be placed; the play is then not saved, since a position inside the
// part saved as the item's would resume the wrong part.
//
// A Jellyfin-protocol play keeps the part's own timeline: its progress reports
// are saved that way (jellycompat), so its stop must not save the other one.
func (h *PlaybackHandler) sessionProgressFrame(ctx context.Context, session *playback.Session, file *models.MediaFile, local float64) (progressFrame, bool) {
	frame, err := h.sessionProgressFrameErr(ctx, session, file, local)
	return frame, err == nil
}

// sessionProgressFrameErr is sessionProgressFrame with the reason a part was
// not placed: errMultipartIncomplete or errMultipartDuration when its timeline
// is incomplete, and the lookup's own error when reading it failed, which a
// stop that can be retried reports instead of finishing without its history.
func (h *PlaybackHandler) sessionProgressFrameErr(ctx context.Context, session *playback.Session, file *models.MediaFile, local float64) (progressFrame, error) {
	if file.PresentationPartTotal > 1 && (session == nil || !session.IsJellyfinCompat) {
		playing, err := h.sessionPlayingFile(ctx, session, file)
		if err != nil {
			return progressFrame{}, err
		}
		file = playing
	}
	duration := float64(file.Duration)
	thresholds := h.playbackThresholdsForFile(ctx, session, file, duration)
	if file.PresentationPartTotal <= 1 || session != nil && session.IsJellyfinCompat {
		return progressFrame{position: local, duration: duration, thresholds: thresholds}, nil
	}
	if !isMultipartVideoV3(file) {
		// Only video parts are saved on the whole-item timeline. Another
		// kind's part (a multipart audiobook, whose client owns its
		// timeline) is never saved here, whatever the session decided.
		return progressFrame{}, errMultipartIncomplete
	}
	parts, err := h.multipartPartsV3(ctx, file, catalog.AccessFilter{})
	if err != nil {
		return progressFrame{}, err
	}
	placement := placeMultipartPartV3(parts, file)
	// A copy that went missing no longer counts toward its part's length.
	// Unless a remaining copy is as long, the item's timeline has shrunk
	// under the sample, which could then finish the item too early.
	if file.MissingSince != nil && placement.length < float64(file.Duration) {
		return progressFrame{}, errMultipartIncomplete
	}
	thresholds.WatchedFromSeconds = placement.total
	if placement.last {
		thresholds.WatchedFromSeconds = placement.offset
	}
	if thresholds.CreditsStartSeconds > 0 {
		thresholds.CreditsStartSeconds += placement.offset
		if !placement.last {
			thresholds.CreditsStartSeconds = 0
		}
	}
	return progressFrame{position: placement.itemPosition(local, file.Duration), duration: placement.total, thresholds: thresholds}, nil
}

// isMultipartTimelineIncomplete reports whether err says a part's timeline is
// incomplete rather than that reading it failed.
func isMultipartTimelineIncomplete(err error) bool {
	return errors.Is(err, errMultipartIncomplete) || errors.Is(err, errMultipartDuration)
}

// sessionPlayingFile is the file whose clock session's position counts. The
// writers load the requested file, which keeps an alternate version's hints,
// but a resume the server maps (applyStartResumeV3) can start a later part
// than the one requested, and a position on that part placed at the requested
// part's offset would save the wrong point.
func (h *PlaybackHandler) sessionPlayingFile(ctx context.Context, session *playback.Session, file *models.MediaFile) (*models.MediaFile, error) {
	if session == nil || session.MediaFileID <= 0 || session.MediaFileID == file.ID {
		return file, nil
	}
	if h.fileResolver == nil {
		return nil, errMultipartIncomplete
	}
	playing, err := h.fileResolver.GetByID(ctx, session.MediaFileID)
	if err != nil {
		if isPlaybackFileLookupMissing(err) {
			return nil, errMultipartIncomplete
		}
		return nil, err
	}
	if playing == nil {
		return nil, errMultipartIncomplete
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
	if file.PresentationPartTotal > 1 && !session.IsJellyfinCompat {
		frame, ok := h.sessionProgressFrame(ctx, session, file, position)
		if !ok {
			return watchsync.ScrobbleEvent{}, false
		}
		position, duration = frame.position, frame.duration
	}
	return h.scrobbleEventForSession(ctx, session, targetID, duration, position), true
}
