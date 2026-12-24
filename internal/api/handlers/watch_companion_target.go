package handlers

import (
	"context"
	"errors"
	"math"
	"net/http"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// PlayTarget is what a title page recaps for the viewer's profile: the movie or
// episode Play starts, the version of it (Play's, or the one the page names) and
// where it resumes.
type PlayTarget struct {
	// ContentID is the movie or episode Play starts.
	ContentID string
	// FileID is the version Play starts, or the one the page named.
	FileID int
	// ResumeSeconds is the profile's resume point in that version, 0 with none
	// and for a part of a split title.
	ResumeSeconds float64
	// CatchUpSuggested is set when the profile started the title and has not
	// watched it for a while (awayWindow). Only the read sets it.
	CatchUpSuggested bool
}

// Resume is ResumeSeconds as a position.
func (t PlayTarget) Resume() time.Duration {
	return time.Duration(math.Round(t.ResumeSeconds * float64(time.Second)))
}

// titlePlaying is playing for a request with no playback attempt, the title
// page's. The title goes through the access rule first, as for any file. Then
// it resolves what Play starts for the viewer's profile: the movie or episode
// the way a card's play_content_id does, and its resume point the way the
// player reads it from the watch detail, which PlayDetail reads without
// preparing a file or queueing work, since the title page asks on every view.
//
// The version is the one the page names in fileID, else the one Play starts
// (the web player's choice, playsFile). A named version must be a file of the
// movie or episode Play starts that the viewer may read under the title, or the
// request answers 404 before the watch detail, a plan, a recap store, the
// limiter or a queue is touched; the page chooses among quality, network tier,
// edition and a manual pick, which only the browser knows, so the server does
// not second-guess a version it may serve. The resume point stays the server's.
// The version Play starts counts only when the viewer may read it too: Play's
// resolver checks that a file is present, not that its probe was accepted, so a
// version the probe rejected is dropped and the title page answers 404. It does
// not fall back to another version.
func (h *WatchCompanionHandler) titlePlaying(ctx context.Context, v ItemViewer, id string, fileID int) (catalog.DialogueTitle, catalog.DialogueFile, PlayTarget, error) {
	notFound := apiError(http.StatusNotFound, "not_found", "File not found")
	title, err := h.dialogueTitle(ctx, v, id)
	if err != nil {
		return catalog.DialogueTitle{}, catalog.DialogueFile{}, PlayTarget{}, err
	}
	input := catalog.PlayableTargetInput{ContentID: id, Type: title.ItemType}
	resolved, err := h.playStarts(ctx, v, input)
	if err != nil {
		return catalog.DialogueTitle{}, catalog.DialogueFile{}, PlayTarget{}, err
	}
	if resolved.ContentID == "" {
		return catalog.DialogueTitle{}, catalog.DialogueFile{}, PlayTarget{}, notFound
	}
	if fileID != 0 {
		if file, ok := dialogueFileOf(title, fileID); !ok || (!title.IsMovie() && file.EpisodeID != resolved.ContentID) {
			return catalog.DialogueTitle{}, catalog.DialogueFile{}, PlayTarget{}, notFound
		}
	}
	detail, err := h.items.PlayDetail(ctx, v.accountID(ctx), v.ProfileID, resolved.ContentID, v.Access)
	if err != nil {
		// Only the read's own 500 has a cause, which decides its status here.
		if cause := errors.Unwrap(err); cause != nil {
			err = h.failure(ctx, "read the play target", cause)
		}
		return catalog.DialogueTitle{}, catalog.DialogueFile{}, PlayTarget{}, err
	}
	target := PlayTarget{ContentID: resolved.ContentID, FileID: playsFile(detail)}
	if fileID != 0 {
		target.FileID = fileID
	}
	if detail.UserData != nil {
		target.ResumeSeconds = detail.UserData.PositionSeconds
	}
	file, readable := dialogueFileOf(title, target.FileID)
	if !readable {
		return catalog.DialogueTitle{}, catalog.DialogueFile{}, PlayTarget{}, notFound
	}
	// A multipart movie or split episode saves its resume point on the whole
	// item (see docs/architecture/multipart-progress.md), which read as a point
	// inside one part would recap past where the viewer stopped. With one part
	// left, only the saved row's point inside it says so.
	if file.File.PresentationPartTotal > 1 || detail.UserData != nil && detail.UserData.FilePositionSeconds != nil {
		target.ResumeSeconds = 0
	}
	return title, file, target, nil
}

// playStarts resolves what Play starts for input, with no ContentID when it
// starts nothing. Unlike resolvePlayableTargets, which treats the target as an
// optional field, it reports a failed read, so a title page does not answer it
// as a missing file.
func (h *WatchCompanionHandler) playStarts(ctx context.Context, v ItemViewer, input catalog.PlayableTargetInput) (catalog.PlayableTarget, error) {
	if h.items.playableTargets == nil {
		return catalog.PlayableTarget{}, nil
	}
	store, _, _ := h.items.viewerUserStore(ctx, v)
	targets, err := h.items.playableTargets.ResolveTargets(ctx, catalog.PlayableTargetQuery{
		UserID: v.accountID(ctx), ProfileID: v.ProfileID, Access: v.Access,
		Items: []catalog.PlayableTargetInput{input}, ProgressStore: store,
	})
	if err != nil {
		return catalog.PlayableTarget{}, h.failure(ctx, "resolve what Play starts", err)
	}
	return targets[input.Key()], nil
}

// playsFile is the version the web player starts for detail, as selectFileId
// in usePlaybackSession.ts chooses it: the one the profile last played while
// it is still listed (from the beginning, the first part of a split version),
// else the default file of the first part of the
// recommended edition (the first playback variant that has a part), else the
// first version.
func playsFile(detail *catalog.WatchDetail) int {
	listed := func(id int) bool {
		return slices.ContainsFunc(detail.Versions, func(v catalog.FileVersion) bool { return v.FileID == id })
	}
	if u := detail.UserData; u != nil && u.LastFileID != nil && listed(*u.LastFileID) {
		if u.PositionSeconds <= 0 {
			return firstPartOf(detail, *u.LastFileID)
		}
		return *u.LastFileID
	}
	for _, variant := range detail.PlaybackVariants {
		if len(variant.Parts) == 0 || len(variant.Parts[0].Versions) == 0 {
			continue
		}
		return partFile(variant.Parts[0])
	}
	if len(detail.Versions) > 0 {
		return detail.Versions[0].FileID
	}
	return 0
}

// firstPartOf is the file that opens the version fileID is a later part of, as
// the web player does when it plays from the beginning; fileID itself when it is
// not a later part.
func firstPartOf(detail *catalog.WatchDetail, fileID int) int {
	holds := func(part catalog.PlaybackVariantPart) bool {
		return slices.ContainsFunc(part.Versions, func(v catalog.FileVersion) bool { return v.FileID == fileID })
	}
	for _, variant := range detail.PlaybackVariants {
		if i := slices.IndexFunc(variant.Parts, holds); i > 0 && len(variant.Parts[0].Versions) > 0 {
			return partFile(variant.Parts[0])
		}
	}
	return fileID
}

// partFile is the version of part, which has one, that plays unless the viewer
// picks another.
func partFile(part catalog.PlaybackVariantPart) int {
	if part.DefaultFileID > 0 {
		return part.DefaultFileID
	}
	return part.Versions[0].FileID
}
