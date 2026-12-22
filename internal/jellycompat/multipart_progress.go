package jellycompat

import (
	"context"
	"slices"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback/parttimeline"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// Jellyfin lists each part of a multipart movie or split episode as a version
// of the item, and a client plays one version on its own clock. Silo saves the
// item's whole timeline beside the file and the position inside it. Reports are
// placed on that timeline here, and a saved point goes back to Jellyfin as the
// position inside its part, with that part listed first because clients open
// the first version unless the viewer picks another.

// compatItemFiles returns the files of a movie or episode in every library.
func compatItemFiles(ctx context.Context, fetcher catalog.FileVersionFetcher, contentID string) ([]*models.MediaFile, error) {
	if fetcher == nil {
		return nil, parttimeline.ErrIncomplete
	}
	files, err := fetcher.GetByEpisodeID(ctx, contentID)
	if err != nil || len(files) > 0 {
		return files, err
	}
	return fetcher.GetByContentID(ctx, contentID)
}

// isVideoPartVersion is parttimeline.IsVideoPart for a listed version.
func isVideoPartVersion(version catalog.FileVersion) bool {
	return parttimeline.IsVideoPart(&models.MediaFile{PresentationKind: version.PresentationKind, PresentationPartTotal: version.PresentationPartTotal})
}

// compatProgress is a reported position as its item saves it.
type compatProgress struct {
	position, duration float64
	thresholds         userstore.ProgressThresholds
	// hints name the file that played, with the position inside it for a part.
	// Nil when the report doesn't identify the file.
	hints *userstore.VersionHints
}

// itemProgress places local, a position on source's clock, on the item. ok is
// false for a part that cannot be placed. Its position is then not saved, since
// it would read as another part's.
func (h *PlaybackHandler) itemProgress(ctx context.Context, itemID string, source *PlaybackMediaSource, identified bool, local float64) (progress compatProgress, ok bool) {
	progress = compatProgress{position: local, thresholds: h.sourceThresholds(ctx, source, identified)}
	if source == nil {
		return progress, true
	}
	progress.duration = float64(source.Version.Duration)
	if !isVideoPartVersion(source.Version) {
		if identified {
			version := source.Version
			progress.hints = &userstore.VersionHints{FileID: source.FileID, Resolution: version.Resolution, HDR: version.HDR, CodecVideo: version.CodecVideo, EditionKey: version.EditionKey}
		}
		return progress, true
	}
	if !identified {
		return compatProgress{}, false
	}
	files, err := compatItemFiles(ctx, h.itemFiles, itemID)
	if err != nil {
		return compatProgress{}, false
	}
	saved, hints, err := placePart(files, source.FileID, local)
	if err != nil {
		return compatProgress{}, false
	}
	progress.position, progress.duration, progress.hints = saved.Position, saved.Duration, hints
	progress.thresholds = saved.Thresholds(progress.thresholds)
	return progress, true
}

// placePart places local inside the part fileID on its item's timeline.
func placePart(files []*models.MediaFile, fileID int, local float64) (parttimeline.Saved, *userstore.VersionHints, error) {
	i := slices.IndexFunc(files, func(file *models.MediaFile) bool { return file != nil && file.ID == fileID })
	if i < 0 || !parttimeline.IsVideoPart(files[i]) {
		return parttimeline.Saved{}, nil, parttimeline.ErrIncomplete
	}
	file := files[i]
	timeline, err := parttimeline.New(files, file)
	if err != nil {
		return parttimeline.Saved{}, nil, err
	}
	saved, err := timeline.Save(file, local)
	if err != nil {
		return parttimeline.Saved{}, nil, err
	}
	hints := userstore.HintsForFile(file)
	hints.FilePositionSeconds = &saved.Local
	return saved, &hints, nil
}

// resumedPart is the index of the part a resolved point is in, or -1 when the
// item has none (see openResumedPart).
func resumedPart(versions []catalog.FileVersion, data *catalog.SeasonUserData) int {
	if data == nil || data.FilePositionSeconds == nil || data.LastFileID == nil {
		return -1
	}
	return slices.IndexFunc(versions, func(version catalog.FileVersion) bool {
		return version.FileID == *data.LastFileID && isVideoPartVersion(version)
	})
}

// openResumedPart resolves the saved point to a part and lists that part first.
// Rows that hold only a whole-item position, such as imports, resolve too. A
// point at the end of a part opens the next one from its start.
func openResumedPart(detail *upstreamItemDetail) {
	versions, data := detail.Versions, detail.UserData
	if data == nil || data.PositionSeconds <= 0 {
		return
	}
	var files []*models.MediaFile
	var anchor *models.MediaFile
	for _, version := range versions {
		if !isVideoPartVersion(version) {
			if data.LastFileID != nil && version.FileID == *data.LastFileID {
				return // last played as a single file
			}
			continue
		}
		file := &models.MediaFile{ID: version.FileID, Duration: version.Duration, EditionKey: version.EditionKey, PresentationKind: version.PresentationKind,
			PresentationGroupKey: version.PresentationGroupKey, PresentationPartIndex: version.PresentationPartIndex, PresentationPartTotal: version.PresentationPartTotal}
		files = append(files, file)
		if data.LastFileID != nil && file.ID == *data.LastFileID {
			anchor = file
		}
	}
	if len(files) == 0 {
		return
	}
	if anchor == nil {
		anchor = slices.MinFunc(files, func(a, b *models.MediaFile) int { return a.PresentationPartIndex - b.PresentationPartIndex })
	}
	row := userstore.WatchProgress{PositionSeconds: data.PositionSeconds, DurationSeconds: data.DurationSeconds, LastFileID: data.LastFileID, FilePositionSeconds: data.FilePositionSeconds}
	point, err := parttimeline.SavedPoint(files, anchor, row)
	if err != nil {
		return
	}
	part, err := parttimeline.Copy(files, anchor, &row, point, func(*models.MediaFile) bool { return true })
	if err != nil {
		return
	}
	data.LastFileID, data.FilePositionSeconds = &part.ID, &point.Local
	i := resumedPart(versions, data)
	detail.DownloadFileID = versions[0].FileID
	opened := versions[i]
	copy(versions[1:i+1], versions[:i])
	versions[0] = opened
}

// playbackVersions is the versions PlaybackInfo offers a client that names none.
// Resuming offers only copies of the part the saved point is in, because the
// start position counts inside it. Starting over lists the first part first.
func playbackVersions(versions []catalog.FileVersion, data *catalog.SeasonUserData, resuming bool) []catalog.FileVersion {
	i := resumedPart(versions, data)
	if i < 0 {
		return versions
	}
	part := versions[i]
	if resuming {
		return slices.DeleteFunc(slices.Clone(versions), func(version catalog.FileVersion) bool {
			return version.EditionKey != part.EditionKey || version.PresentationGroupKey != part.PresentationGroupKey ||
				version.PresentationPartIndex != part.PresentationPartIndex
		})
	}
	ordered := slices.Clone(versions)
	slices.SortStableFunc(ordered, func(a, b catalog.FileVersion) int { return a.PresentationPartIndex - b.PresentationPartIndex })
	return ordered
}

// editedPosition places the position a client sets for an item without playing
// it. local counts inside the part last played, or the first part. percent
// counts on the whole item. A single-file item keeps the plain position.
func editedPosition(files []*models.MediaFile, lastFileID *int, edit userstore.JellycompatProgressEdit, percent *float64) userstore.JellycompatProgressEdit {
	var part *models.MediaFile
	for _, file := range files {
		if file == nil || file.MissingSince != nil || !parttimeline.IsVideoPart(file) {
			continue
		}
		if lastFileID != nil && file.ID == *lastFileID {
			part = file
			break
		}
		if part == nil || file.PresentationPartIndex < part.PresentationPartIndex ||
			file.PresentationPartIndex == part.PresentationPartIndex && file.ID < part.ID {
			part = file
		}
	}
	if part == nil {
		return edit
	}
	local := edit.PositionSeconds
	if percent != nil {
		timeline, err := parttimeline.New(files, part)
		if err != nil {
			return edit
		}
		point := timeline.At(timeline.Total() * *percent / 100)
		if part, err = parttimeline.Copy(files, part, nil, point, func(*models.MediaFile) bool { return true }); err != nil {
			return edit
		}
		local = point.Local
	}
	saved, _, err := placePart(files, part.ID, local)
	if err != nil {
		return edit
	}
	edit.PositionSeconds, edit.DurationSeconds = saved.Position, saved.Duration
	edit.FileID, edit.FilePositionSeconds = &part.ID, &saved.Local
	return edit
}
