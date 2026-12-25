package handlers

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// sourceReachV3 is what one start or replan has learned about media files it
// could not reach. Planning looks at the same files several times, and the
// versions of a title often share a drive: a file found out of reach is not
// looked for again, and the request's missing-file checks share one deadline,
// so a drive that does not answer them costs missingFileCheckTimeout once
// rather than once per version.
type sourceReachV3 struct {
	mu sync.Mutex
	// deadline ends the request's missing-file checks. It starts at the first
	// check, so the work before it doesn't use it up.
	deadline time.Time
	// outOfReach holds the IDs of files that were not found but may still
	// exist, and of versions a start left out because it could not stat them.
	outOfReach map[int]struct{}
}

type sourceReachKeyV3 struct{}

func withSourceReachV3(ctx context.Context) context.Context {
	return context.WithValue(ctx, sourceReachKeyV3{}, &sourceReachV3{outOfReach: map[int]struct{}{}})
}

func sourceReachFromContext(ctx context.Context) *sourceReachV3 {
	reach, _ := ctx.Value(sourceReachKeyV3{}).(*sourceReachV3)
	return reach
}

// sourceOutOfReachV3 reports whether this start or replan already found file
// out of reach. It is always false for other requests.
func sourceOutOfReachV3(ctx context.Context, file *models.MediaFile) bool {
	reach := sourceReachFromContext(ctx)
	if reach == nil || file == nil {
		return false
	}
	reach.mu.Lock()
	defer reach.mu.Unlock()
	_, found := reach.outOfReach[file.ID]
	return found
}

func markSourceOutOfReachV3(ctx context.Context, file *models.MediaFile) {
	reach := sourceReachFromContext(ctx)
	if reach == nil {
		return
	}
	reach.mu.Lock()
	defer reach.mu.Unlock()
	reach.outOfReach[file.ID] = struct{}{}
}

// missingFileCheckContext bounds one missing-file check: by the deadline the
// checks of a start or replan share, or by a deadline of its own.
func missingFileCheckContext(ctx context.Context) (context.Context, context.CancelFunc) {
	reach := sourceReachFromContext(ctx)
	if reach == nil {
		return context.WithTimeout(ctx, missingFileCheckTimeout)
	}
	reach.mu.Lock()
	defer reach.mu.Unlock()
	if reach.deadline.IsZero() {
		reach.deadline = time.Now().Add(missingFileCheckTimeout)
	}
	return context.WithDeadline(ctx, reach.deadline)
}

// danglingLinkAbove returns the symlink that keeps path, which was not found,
// from resolving: path itself or the nearest folder above it that exists, when
// that is a link to nothing. It returns "" when no link is in the way, so path
// really has no entry. An error means the walk could not tell.
//
// A link into a mount dangles while the mount is gone, and also after its
// target is deleted. The two look the same, so the scanner protects what is
// cataloged at or under a dangling link until the link itself is removed.
func danglingLinkAbove(ctx context.Context, path string) (string, error) {
	for {
		info, err := fspath.LstatContext(ctx, path)
		if err == nil {
			if info.Mode()&os.ModeSymlink == 0 {
				return "", nil
			}
			_, err = fspath.StatContext(ctx, path)
			if errors.Is(err, os.ErrNotExist) {
				return path, nil
			}
			return "", err
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(path)
		if parent == path {
			return "", nil
		}
		path = parent
	}
}

// canStartAnotherVersionV3 reports whether a start whose requested file failed
// its preflight may play another version instead: the file may only be out of
// reach, the request leaves the version to the server (a watch party's start
// does not), and a version the viewer may play is there.
func (h *PlaybackHandler) canStartAnotherVersionV3(r *http.Request, req playback.StartRequestV3, requestedFile *models.MediaFile, preflightErr error) bool {
	ctx := r.Context()
	if !isPlaybackFileUnconfirmed(preflightErr) || !req.AllowsAlternateVersions() {
		return false
	}
	// A resume can move a version in several parts to another of its parts,
	// which is likely out of reach as well. Those starts keep failing.
	if requestedFile.PresentationPartTotal > 1 {
		return false
	}
	alternates, err := h.findAlternateFiles(ctx, requestedFile, requestAccessFilter(r))
	return err == nil && len(reachableVersionsV3(ctx, alternates)) > 0
}

// reachableVersionsV3 returns the versions that are there. It looks for all of
// them at once, for at most missingFileCheckTimeout, and leaves those it can't
// stat out of the rest of the start.
func reachableVersionsV3(ctx context.Context, versions []*models.MediaFile) []*models.MediaFile {
	checkCtx, cancel := context.WithTimeout(ctx, missingFileCheckTimeout)
	defer cancel()
	errs := make([]error, len(versions))
	var checks sync.WaitGroup
	for i, version := range versions {
		checks.Go(func() { _, errs[i] = fspath.StatContext(checkCtx, version.FilePath) })
	}
	checks.Wait()
	reachable := make([]*models.MediaFile, 0, len(versions))
	for i, version := range versions {
		if errs[i] != nil {
			markSourceOutOfReachV3(ctx, version)
			continue
		}
		reachable = append(reachable, version)
	}
	return reachable
}

// Bound opens that a hung mount can leave behind after the start stops waiting.
var directVersionSidecarOpensV3 = fspath.NewOpenLimit(8)

// reachableSelectedSidecarV3 checks only a selected external track. Embedded
// tracks share the video path, which the caller has already checked. The check
// ends with the request's other missing-file checks.
func reachableSelectedSidecarV3(ctx context.Context, file *models.MediaFile, index *int) bool {
	if index == nil || *index >= len(file.ExternalSubtitles) {
		return true
	}
	ctx, cancel := missingFileCheckContext(ctx)
	defer cancel()
	info, err := directVersionSidecarOpensV3.StatOpenContext(ctx, file.ExternalSubtitles[*index].Path)
	return err == nil && info.Mode().IsRegular()
}

// outOfReachResultV3 stands in for the plan of a requested file that is out of
// reach, so the start looks for another version as it does after a refusal.
// When none plays, the start answers with its preflight error, not with this.
func outOfReachResultV3() playback.PlannerResultV3 {
	return playback.PlannerResultV3{Terminal: &playback.TerminalV3{
		Reason:  playback.TerminalSourceUnreadableV3,
		Message: playback.TerminalSourceUnreadableMessageV3,
	}}
}
