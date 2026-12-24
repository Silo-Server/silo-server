package catalog

import (
	"context"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// unprobedFileEnsurer has a file that a page doesn't wait for and that a probe
// would repair. It fails the test when a page asks for the copy-safety verdict,
// which would probe the incomplete file after all.
type unprobedFileEnsurer struct{ t *testing.T }

func (unprobedFileEnsurer) EnsureProbeForPage(_ context.Context, file *models.MediaFile) (*models.MediaFile, error) {
	return file, errors.New("incomplete")
}

func (unprobedFileEnsurer) EnsureProbeOnly(_ context.Context, file *models.MediaFile) (*models.MediaFile, error) {
	return &models.MediaFile{ID: file.ID, CodecVideo: "h264"}, nil
}

func (e unprobedFileEnsurer) EnsureCopySafetyCached(_ context.Context, file *models.MediaFile) (*models.MediaFile, error) {
	e.t.Error("a page asked for the copy-safety verdict of an incomplete file")
	return file, nil
}

// Jellyfin clients prepare playback from the item detail, so that read has to
// wait for the probe an item page and a watch page skip.
func TestOnlyReadsThatPreparePlaybackWaitForAFailedProbe(t *testing.T) {
	s := &DetailService{probeEnsurer: unprobedFileEnsurer{t}}
	files := []*models.MediaFile{{ID: 1}}

	if got := s.prepareBrowseFiles(t.Context(), files); len(got) != 1 || got[0].CodecVideo != "" {
		t.Errorf("item page files = %+v, want the stored row", got)
	}
	if got := s.preparePlaybackFiles(t.Context(), files); len(got) != 1 || got[0].CodecVideo != "" {
		t.Errorf("watch page files = %+v, want the stored row", got)
	}
	if got := s.prepareBrowseFiles(WithPlaybackProbes(t.Context()), files); len(got) != 1 || got[0].CodecVideo != "h264" {
		t.Errorf("playback files = %+v, want the repaired row", got)
	}
}
