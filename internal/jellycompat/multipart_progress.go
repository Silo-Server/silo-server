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

// savedPart is the file that resumes row, and the position inside it. Rows that
// hold only a whole-item position, such as imports, resolve too. A point at the
// end of a part resolves to the start of the next one. ok is false for an item
// without parts and for a point that can't be placed.
func savedPart(files []*models.MediaFile, row userstore.WatchProgress) (part *models.MediaFile, local float64, ok bool) {
	var parts []*models.MediaFile
	var anchor *models.MediaFile
	for _, file := range files {
		last := row.LastFileID != nil && file.ID == *row.LastFileID
		if !parttimeline.IsVideoPart(file) {
			if last {
				return nil, 0, false // last played as a single file
			}
			continue
		}
		parts = append(parts, file)
		if last {
			anchor = file
		}
	}
	if len(parts) == 0 {
		return nil, 0, false
	}
	if anchor == nil {
		anchor = slices.MinFunc(parts, func(a, b *models.MediaFile) int { return a.PresentationPartIndex - b.PresentationPartIndex })
	}
	point, err := parttimeline.SavedPoint(parts, anchor, row)
	if err != nil {
		return nil, 0, false
	}
	part, err = parttimeline.Copy(parts, anchor, &row, point, func(*models.MediaFile) bool { return true })
	return part, point.Local, err == nil
}

// openResumedPart lists the part that resumes the saved point first.
func openResumedPart(detail *upstreamItemDetail) {
	versions, data := detail.Versions, detail.UserData
	if data == nil || data.PositionSeconds <= 0 {
		return
	}
	files := make([]*models.MediaFile, 0, len(versions))
	for _, version := range versions {
		files = append(files, &models.MediaFile{ID: version.FileID, MediaFolderID: version.LibraryID, Duration: version.Duration,
			EditionKey: version.EditionKey, PresentationKind: version.PresentationKind, PresentationGroupKey: version.PresentationGroupKey,
			PresentationPartIndex: version.PresentationPartIndex, PresentationPartTotal: version.PresentationPartTotal})
	}
	row := userstore.WatchProgress{PositionSeconds: data.PositionSeconds, DurationSeconds: data.DurationSeconds,
		LastFileID: data.LastFileID, FilePositionSeconds: data.FilePositionSeconds}
	part, local, ok := savedPart(files, row)
	if !ok {
		data.FilePositionSeconds = positionWithoutParts(files, row)
		return
	}
	data.LastFileID, data.FilePositionSeconds = &part.ID, &local
	i := resumedPart(versions, data)
	detail.DownloadFileID = versions[0].FileID
	opened := versions[i]
	copy(versions[1:i+1], versions[:i])
	versions[0] = opened
}

// openListedPart does the same for the row behind a list entry, which carries no
// versions. It reads files only for a row with a position inside a part.
func openListedPart(ctx context.Context, fetcher catalog.FileVersionFetcher, row *userstore.WatchProgress) {
	if row.PositionSeconds <= 0 || row.FilePositionSeconds == nil {
		return
	}
	files, err := compatItemFiles(ctx, fetcher, row.MediaItemID)
	if err != nil {
		return // the entry keeps the position it was saved with
	}
	if part, local, ok := savedPart(files, *row); ok {
		row.LastFileID, row.FilePositionSeconds = &part.ID, &local
		return
	}
	row.FilePositionSeconds = positionWithoutParts(files, *row)
}

// positionWithoutParts is row's position inside an item that has no parts any
// more, such as a split movie that one file replaced. A row it can't place keeps
// its own.
func positionWithoutParts(files []*models.MediaFile, row userstore.WatchProgress) *float64 {
	present := slices.DeleteFunc(slices.Clone(files), func(file *models.MediaFile) bool { return file.MissingSince != nil })
	if row.FilePositionSeconds == nil || len(present) == 0 || slices.ContainsFunc(present, parttimeline.IsVideoPart) {
		return row.FilePositionSeconds
	}
	position, hold := parttimeline.LoneStart(present[0], row, nil)
	if hold > 0 {
		return row.FilePositionSeconds
	}
	return &position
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
// it. The position counts inside the part the client was shown for saved, or the
// first part when it was shown none. percent counts on the whole item. A
// single-file item, or one last played as a single file, keeps the plain
// position. An error means the parts can't be placed now, such as when one is
// missing.
func editedPosition(files []*models.MediaFile, saved *upstreamProgress, edit userstore.JellycompatProgressEdit, percent *float64) (userstore.JellycompatProgressEdit, error) {
	var part *models.MediaFile
	if saved != nil {
		if slices.ContainsFunc(files, func(file *models.MediaFile) bool {
			return saved.LastFileID != nil && file.ID == *saved.LastFileID && !parttimeline.IsVideoPart(file)
		}) {
			return edit, nil
		}
		if saved.PositionSeconds > 0 {
			part, _, _ = savedPart(files, fromUpstreamProgress(*saved))
		}
	}
	if part == nil {
		for _, file := range files {
			if file.MissingSince != nil || !parttimeline.IsVideoPart(file) {
				continue
			}
			if part == nil || file.PresentationPartIndex < part.PresentationPartIndex ||
				file.PresentationPartIndex == part.PresentationPartIndex && file.ID < part.ID {
				part = file
			}
		}
	}
	if part == nil {
		return edit, nil
	}
	local := edit.PositionSeconds
	if percent != nil {
		var err error
		if part, local, err = partAtPercent(files, part, *percent); err != nil {
			return edit, err
		}
	}
	placed, _, err := placePart(files, part.ID, local)
	if err != nil {
		return edit, err
	}
	edit.PositionSeconds, edit.DurationSeconds = placed.Position, placed.Duration
	edit.FileID, edit.FilePositionSeconds = &part.ID, &placed.Local
	return edit, nil
}

// partAtPercent is the copy that plays percent of the whole item part belongs
// to, and the position inside it.
func partAtPercent(files []*models.MediaFile, part *models.MediaFile, percent float64) (*models.MediaFile, float64, error) {
	timeline, err := parttimeline.New(files, part)
	if err != nil {
		return nil, 0, err
	}
	point := timeline.At(timeline.Total() * percent / 100)
	anyFile := func(*models.MediaFile) bool { return true }
	target, err := parttimeline.Copy(files, part, nil, point, anyFile)
	if err != nil {
		// 100 percent is the end of the last part, which no copy plays past.
		target, err = parttimeline.Copy(files, part, nil, parttimeline.Point{Index: point.Index}, anyFile)
	}
	return target, point.Local, err
}
