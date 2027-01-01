package catalog

import (
	"context"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// unprobedFileEnsurer has a file that a page doesn't wait for and that a probe
// would repair. It counts the reads that wait for a probe.
type unprobedFileEnsurer struct{ waits int }

func (*unprobedFileEnsurer) EnsureProbeForPage(_ context.Context, file *models.MediaFile) (*models.MediaFile, error) {
	return file, errors.New("incomplete")
}

func (e *unprobedFileEnsurer) EnsureProbeOnly(_ context.Context, file *models.MediaFile) (*models.MediaFile, error) {
	e.waits++
	return &models.MediaFile{ID: file.ID, CodecVideo: "h264"}, nil
}

func (e *unprobedFileEnsurer) EnsureCopySafetyCached(ctx context.Context, file *models.MediaFile) (*models.MediaFile, error) {
	return e.EnsureProbeOnly(ctx, file)
}

// A read that picks a file to send has to wait for the probe an item page and a
// watch page skip. It waits once: a damaged file is probed on every call.
func TestOnlyReadsThatPickAFileWaitForAFailedProbe(t *testing.T) {
	files := []*models.MediaFile{{ID: 1}}
	for _, watch := range []bool{false, true} {
		for _, picks := range []bool{false, true} {
			ctx, codec, waits := t.Context(), "", 0
			if picks {
				ctx, codec, waits = WithPlaybackProbes(ctx), "h264", 1
			}
			ensurer := &unprobedFileEnsurer{}
			got := (&DetailService{probeEnsurer: ensurer}).prepareFiles(ctx, files, watch)
			if len(got) != 1 || got[0].CodecVideo != codec || ensurer.waits != waits {
				t.Errorf("watch = %v, picks a file = %v: files %+v after %d waits, want codec %q after %d", watch, picks, got, ensurer.waits, codec, waits)
			}
		}
	}
}
