package chapterthumbs

import (
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

const markerSnapshotTTL = 15 * time.Minute
const markerSnapshotLimit = 512

type markerThumbnailSnapshot struct {
	file    models.MediaFile
	expires time.Time
}

type markerThumbnailPreparer interface {
	PrepareMarkerThumbnailState(context.Context, *models.MediaFile) (*models.MediaFile, error)
}

// PrepareMarkerFile is called after a successful provider lookup pass,
// including an on-demand pass that takes answers from memory. A read answered
// wholly from memory, with no pass, does not call it; such a read happens only
// while it shows the ranges this replica's last pass prepared. It never
// fetches providers in the background. It returns the error that kept it from
// registering the images, which it also logs; a file it fences out, or whose
// library has marker images off, is no error.
// The caller owns file; refreshing its image metadata also supports watch reads.
func (s *Service) PrepareMarkerFile(ctx context.Context, file *models.MediaFile) error {
	if file == nil {
		return nil
	}
	if file.MarkerThumbnailBaseSegments == nil {
		s.QueueFileIDs(ctx, []int{file.ID})
		return nil
	}
	repo, ok := s.fileRepo.(markerThumbnailPreparer)
	if !ok {
		return nil
	}
	prepared, err := repo.PrepareMarkerThumbnailState(ctx, file)
	if err != nil {
		slog.WarnContext(ctx, "prepare on-demand marker thumbnails failed", "component", "chapterthumbs", "file_id", file.ID, "error", err)
		return err
	}
	if prepared == nil {
		return nil
	}
	file.MarkerThumbnails = prepared.MarkerThumbnails
	snapshot := *prepared
	snapshot.MarkerSegments = slices.Clone(models.EffectiveMarkerSegments(prepared))
	snapshot.MarkerThumbnailBaseSegments = slices.Clone(prepared.MarkerThumbnailBaseSegments)
	now := s.now()
	s.mu.Lock()
	if s.markerSnapshots == nil {
		s.markerSnapshots = make(map[int]markerThumbnailSnapshot)
	}
	for id, entry := range s.markerSnapshots {
		if !entry.expires.After(now) {
			delete(s.markerSnapshots, id)
		}
	}
	if _, ok := s.markerSnapshots[file.ID]; !ok && len(s.markerSnapshots) >= markerSnapshotLimit {
		var oldestID int
		var oldest time.Time
		for id, entry := range s.markerSnapshots {
			if oldest.IsZero() || entry.expires.Before(oldest) {
				oldestID, oldest = id, entry.expires
			}
		}
		delete(s.markerSnapshots, oldestID)
	}
	s.markerSnapshots[file.ID] = markerThumbnailSnapshot{file: snapshot, expires: now.Add(markerSnapshotTTL)}
	s.mu.Unlock()
	s.QueueFileIDs(ctx, []int{file.ID})
	return nil
}

// markerSnapshotExpiry changes whenever a lookup stores a new snapshot.
func (s *Service) markerSnapshotExpiry(fileID int) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.markerSnapshots[fileID].expires
}

// withMarkerSnapshot overlays the provider ranges of a recent lookup on file.
// A rename does not void the snapshot: the ranges describe the bytes, and the
// identity check below rejects stored images computed for another path.
func (s *Service) withMarkerSnapshot(file *models.MediaFile) *models.MediaFile {
	s.mu.Lock()
	entry, ok := s.markerSnapshots[file.ID]
	s.mu.Unlock()
	if !ok || !entry.expires.After(s.now()) || models.MarkerFileIdentity(file) != models.MarkerFileIdentity(&entry.file) ||
		!slices.Equal(models.EffectiveMarkerSegments(file), entry.file.MarkerThumbnailBaseSegments) {
		return file
	}
	overlay := *file
	overlay.MarkerSegments = entry.file.MarkerSegments
	// The snapshot contains the complete effective set. A successful provider
	// miss must not resurrect a removed kind through canonical legacy fallback.
	overlay.IntroStart, overlay.IntroEnd = nil, nil
	overlay.CreditsStart, overlay.CreditsEnd = nil, nil
	overlay.RecapStart, overlay.RecapEnd = nil, nil
	overlay.PreviewStart, overlay.PreviewEnd = nil, nil
	overlay.MarkerThumbnailBaseSegments = entry.file.MarkerThumbnailBaseSegments
	// Never resurrect images from a superseded provider inventory.
	candidates := models.EffectiveMarkerThumbnails(&overlay)
	if len(candidates) != len(file.MarkerThumbnails) {
		return file
	}
	for i := range candidates {
		if candidates[i].Identity != file.MarkerThumbnails[i].Identity {
			return file
		}
	}
	return &overlay
}
