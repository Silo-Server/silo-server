package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/rootcheck"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/internal/scantrigger"
)

// MissingFileMarker marks media files as missing when playback discovers they
// no longer exist on disk.
type MissingFileMarker interface {
	// LibraryRoots returns the configured root paths of a library.
	LibraryRoots(ctx context.Context, folderID int) ([]string, error)
	MarkMissing(ctx context.Context, folderID, id int, filePath string, since time.Time) error
}

// missingFileCheckTimeout bounds how long a request waits to learn whether
// files it could not find were deleted or their storage is offline. Storage
// that does not answer in time counts as offline here, and a scan, which
// waits longer, settles the file.
const missingFileCheckTimeout = 2 * time.Second

type playbackFilePreflightError struct {
	notFound bool
	// unconfirmed is set with notFound when the file was not found but may
	// only be out of reach, so it was not marked missing.
	unconfirmed bool
	err         error
}

func (e *playbackFilePreflightError) Error() string {
	if e == nil {
		return ""
	}
	if e.unconfirmed {
		return "source media file is out of reach"
	}
	if e.notFound {
		return "source media file is missing"
	}
	if e.err != nil {
		return fmt.Sprintf("failed to access media file: %v", e.err)
	}
	return "failed to access media file"
}

func (e *playbackFilePreflightError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

func isPlaybackFileMissing(err error) bool {
	var target *playbackFilePreflightError
	return errors.As(err, &target) && target.notFound
}

// isPlaybackFileUnconfirmed reports the part of isPlaybackFileMissing where the
// file may only be out of reach.
func isPlaybackFileUnconfirmed(err error) bool {
	target, ok := errors.AsType[*playbackFilePreflightError](err)
	return ok && target.unconfirmed
}

// playbackFileMissingMessage is what a client is told about an error that
// isPlaybackFileMissing reports. The status is the same for a deleted file and
// one out of reach: the web player retries a 503 start for up to a minute
// before it shows the viewer an answer.
func playbackFileMissingMessage(err error) string {
	if isPlaybackFileUnconfirmed(err) {
		return "Source media file can't be reached right now. Its storage may be offline."
	}
	return "Source media file is missing"
}

func isPlaybackFileLookupMissing(err error) bool {
	return errors.Is(err, scanner.ErrFileNotFound) || errors.Is(err, playback.ErrFileNotFound)
}

func writePlaybackFilePreflightError(w http.ResponseWriter, err error) {
	if isPlaybackFileMissing(err) {
		writeError(w, http.StatusNotFound, "not_found", playbackFileMissingMessage(err))
		return
	}
	writeError(w, http.StatusInternalServerError, "internal_error", "Failed to access source media file")
}

const playbackSessionNotFoundErrorCode = "playback_session_not_found"

func writePlaybackSessionNotFound(w http.ResponseWriter) {
	writeError(w, http.StatusNotFound, playbackSessionNotFoundErrorCode, "Playback session not found")
}

// playbackSessionEndedErrorCode is the answer for a session the player must
// not resume: an administrator, the paused timeout or the lack of playback
// progress ended it, or (on media)
// no rebuild can serve the playlist it holds or the transport it names is
// denied. A session's stream deny marker stops every token from serving or
// reconstructing it, however it ended; see writeDeniedPlaybackSession for the
// answer a request for a denied session gets.
const playbackSessionEndedErrorCode = "playback_session_ended"

var errPlaybackSessionEnded = errors.New("playback session has ended")

func writePlaybackSessionEnded(w http.ResponseWriter) {
	writeError(w, http.StatusGone, playbackSessionEndedErrorCode, "Playback session has ended")
}

// writePlaybackReconstructionError distinguishes temporary keyframe reads
// from a denied session or a playlist the executor can no longer reproduce.
func writePlaybackReconstructionError(w http.ResponseWriter, r *http.Request, store playback.PlanStoreV3, sessionID string, err error) bool {
	switch {
	case errors.Is(err, errPlaybackSessionEnded):
		writeDeniedPlaybackSession(w, r, store, sessionID)
	case errors.Is(err, playback.ErrKeyframePlanUnavailable):
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Transcode session is temporarily unavailable")
	case errors.Is(err, playback.ErrKeyframePlanChanged):
		writePlaybackSessionEnded(w)
	default:
		return false
	}
	return true
}

// writeDeniedPlaybackSession answers a media request for a session whose
// stream deny marker is set. The marker withholds the bytes for every way a
// session ends; the status tells the owner which end it was, the way progress
// and replan answer (docs/playback-api.md): 410 playback_session_ended when an
// administrator, the paused timeout or the lack of playback progress ended the
// attempt, so the player leaves, and 404 for any other end (an idle expiry, the client's own stop,
// an abort), so a player resuming after a long pause starts over at its
// position instead of giving up (issue #5500).
func writeDeniedPlaybackSession(w http.ResponseWriter, r *http.Request, store playback.PlanStoreV3, sessionID string) {
	// The answer depends on who asks, so no cache may keep it.
	w.Header().Set("Cache-Control", "no-store")
	writeAPIError(w, deniedPlaybackSessionError(r.Context(), store, sessionID))
}

// deniedPlaybackSessionError is writeDeniedPlaybackSession's answer as an
// error. Only the attempt's account (and profile, when the request selects
// one, as requireOwningProfile admits) learns that the end was final; anyone
// else and an unknown attempt get the 404. A store that fails the read gets a
// retryable 503, as replan answers: a 404 would send the player to a new
// session although an administrator may have ended this one. It reads only the
// attempt's identity, which carries the stop, not the plan.
func deniedPlaybackSessionError(ctx context.Context, store playback.PlanStoreV3, sessionID string) *APIError {
	// The store keys attempts by canonical UUID; a durable store answers any
	// other id with a query error, not a miss.
	if store != nil && validatePlaybackSessionID(sessionID) == nil {
		attempt, err := store.GetAttemptIdentity(ctx, sessionID)
		if err != nil && !errors.Is(err, playback.ErrSessionNotFound) {
			slog.WarnContext(ctx, "could not read the playback attempt of a denied session",
				"component", "api", "playback_session_id", sessionID, "error", err)
			return apiError(http.StatusServiceUnavailable, "unavailable", "Playback state is temporarily unavailable")
		}
		profileID := apimw.GetProfileID(ctx)
		if err == nil && attempt != nil && attempt.Stopped && attempt.UserID == apimw.GetUserID(ctx) &&
			mayReadSessionOf(profileID, attempt.ProfileID) &&
			finalStopError(sessionID, attempt.StopID, attempt.ClientFeatures) != nil {
			return apiError(http.StatusGone, playbackSessionEndedErrorCode, "Playback session has ended")
		}
	}
	return apiError(http.StatusNotFound, playbackSessionNotFoundErrorCode, "Playback session not found")
}

var errPlaybackTransportSuperseded = errors.New("playback transport superseded")

func writePlaybackTransportSupersededError(w http.ResponseWriter, err error) bool {
	if !errors.Is(err, errPlaybackTransportSuperseded) {
		return false
	}
	w.Header().Set(playback.ErrorHeader, playback.TransportSupersededCode)
	writeError(w, http.StatusNotFound, playback.TransportSupersededCode, playback.TransportSupersededMessage)
	return true
}

func preflightPlaybackFile(
	ctx context.Context,
	file *models.MediaFile,
	marker MissingFileMarker,
	eventsHub *evt.Hub,
) error {
	if file == nil {
		return &playbackFilePreflightError{notFound: true}
	}
	if file.MissingSince != nil {
		return &playbackFilePreflightError{notFound: true}
	}
	if sourceOutOfReachV3(ctx, file) {
		return &playbackFilePreflightError{notFound: true, unconfirmed: true, err: os.ErrNotExist}
	}

	if _, err := fspath.StatContext(ctx, file.FilePath); err != nil {
		if os.IsNotExist(err) {
			return resolveVanishedPlaybackFile(ctx, file, marker, eventsHub, err)
		}
		return &playbackFilePreflightError{err: err}
	}

	return nil
}

// resolveVanishedPlaybackFile decides what a file that failed to stat with
// statErr, a not-exist error, means. At or under a dangling symlink, or under a
// library root that is unreachable or empty (the sign of a lost mount), it says
// nothing about the file, so the file stays listed, as it does for the scanner.
// Otherwise the file is marked missing. It returns nil when the file is back.
func resolveVanishedPlaybackFile(
	ctx context.Context,
	file *models.MediaFile,
	marker MissingFileMarker,
	eventsHub *evt.Hub,
	statErr error,
) error {
	if marker != nil {
		checkCtx, cancel := missingFileCheckContext(ctx)
		defer cancel()
		// The links first: a root lost after this look is caught by its probe,
		// where the walk alone would see a folder that no longer exists.
		danglingLink, err := danglingLinkAbove(checkCtx, file.FilePath)
		var offline []string
		if err == nil && danglingLink == "" {
			offline, err = offlineLibraryRoots(checkCtx, file, marker)
		}
		if err == nil && danglingLink == "" && len(offline) == 0 {
			// The root may have come back since the first look at the file.
			_, lookErr := fspath.StatContext(checkCtx, file.FilePath)
			switch {
			case lookErr == nil:
				return nil
			case checkCtx.Err() != nil:
				err = checkCtx.Err()
			case !os.IsNotExist(lookErr):
				return &playbackFilePreflightError{err: lookErr}
			}
		}
		if err != nil || danglingLink != "" || len(offline) > 0 {
			slog.WarnContext(ctx, "playback file not found, but its storage may be offline; leaving it listed", "component", "api",
				"file_id", file.ID,
				"path", file.FilePath,
				"dangling_link", danglingLink,
				"offline_roots", offline,
				"error", err,
			)
			markSourceOutOfReachV3(ctx, file)
			return &playbackFilePreflightError{notFound: true, unconfirmed: true, err: statErr}
		}
	}
	markPlaybackFileMissing(ctx, file, marker, eventsHub)
	return &playbackFilePreflightError{notFound: true, err: statErr}
}

// offlineLibraryRoots returns the configured library roots holding file that
// are unreachable or empty. The file itself is cataloged under them, so an
// empty one is suspect without asking the catalog.
func offlineLibraryRoots(ctx context.Context, file *models.MediaFile, marker MissingFileMarker) ([]string, error) {
	roots, err := marker.LibraryRoots(ctx, file.MediaFolderID)
	if err != nil {
		return nil, err
	}
	var holding, offline []string
	for _, root := range roots {
		if scantrigger.PathWithinRoot(file.FilePath, root) {
			holding = append(holding, root)
		}
	}
	// Callers share a probe in progress, so the first can be one that began
	// listing the root before its mount was lost. The second cannot.
	for range 2 {
		for i, probe := range rootcheck.ProbeManyWithTimeout(ctx, holding, missingFileCheckTimeout) {
			if !probe.Reachable || probe.Empty {
				offline = append(offline, holding[i])
			}
		}
		if len(offline) > 0 {
			break
		}
	}
	return offline, nil
}

func markPlaybackFileMissing(
	ctx context.Context,
	file *models.MediaFile,
	marker MissingFileMarker,
	eventsHub *evt.Hub,
) {
	if file == nil {
		return
	}

	since := time.Now().UTC()
	if marker != nil {
		if err := marker.MarkMissing(ctx, file.MediaFolderID, file.ID, file.FilePath, since); err != nil {
			if isPlaybackFileLookupMissing(err) {
				// The file no longer belongs to the library and path we checked.
				return
			}
			slog.WarnContext(ctx, "failed to mark playback file missing", "component", "api",
				"file_id", file.ID,
				"path", file.FilePath,
				"error", err,
			)
		}
	}

	file.MissingSince = &since
	contentID := playbackProgressTarget(file)
	if contentID != "" && eventsHub != nil {
		publishEventMetadataUpdate(ctx, eventsHub, file.MediaFolderID, contentID)
	}
}

// mayReadSessionOf is requireOwningProfile's rule for a request that selected
// profileID, "" for none.
func mayReadSessionOf(profileID, sessionProfileID string) bool {
	if _, guest := playback.PartyGuestID(sessionProfileID); guest {
		return profileID == sessionProfileID
	}
	return profileID == "" || sessionProfileID == "" || profileID == sessionProfileID
}

// requireOwningProfile refuses a media request that selects a profile other
// than the one the session was started for. Account ownership is checked by
// the session loaders; this adds the household-profile half so a restricted
// profile cannot read another profile's session by id. A request that selects
// no profile (media elements that cannot set headers) is admitted on account
// ownership alone, as on the v1 bridge, except to a Watch Party guest's
// session: that one only runs under the host's account.
func requireOwningProfile(w http.ResponseWriter, r *http.Request, session *playback.Session) bool {
	if session == nil {
		return true
	}
	profileID := apimw.GetProfileID(r.Context())
	if mayReadSessionOf(profileID, session.ProfileID) {
		return true
	}
	writeError(w, http.StatusForbidden, "forbidden", "Session belongs to another profile")
	return false
}
