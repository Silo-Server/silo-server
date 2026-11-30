package metadata

import (
	"context"
	"fmt"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/notifications"
)

type availabilityCall struct {
	library     int
	fullLibrary bool
	paths       []string
	kinds       notifications.AvailabilityKinds
}

type fakeAvailabilityRecorder struct{ calls []availabilityCall }

func (r *fakeAvailabilityRecorder) HandleIngestCompleted(_ context.Context, libraryID int, fullLibrary bool, scopePaths []string, kinds notifications.AvailabilityKinds) {
	r.calls = append(r.calls, availabilityCall{libraryID, fullLibrary, scopePaths, kinds})
}

// A series root the background worker processes after its scan ended records
// episode availability for that root, so a release notifies without waiting
// for the next scan (#5420), from the worker loop and from the scheduled match
// task alike (#5627 review).
func TestBackgroundSeriesRootRecordsEpisodeAvailability(t *testing.T) {
	for name, run := range map[string]func(context.Context, *MatchWorker){
		"match worker loop":    func(ctx context.Context, w *MatchWorker) { w.processBackgroundSeriesQueue(ctx) },
		"scheduled match task": func(ctx context.Context, w *MatchWorker) { _, _ = w.ProcessBatch(ctx) },
	} {
		t.Run(name, func(t *testing.T) { testBackgroundSeriesRootRecordsEpisodeAvailability(t, run) })
	}
}

func testBackgroundSeriesRootRecordsEpisodeAvailability(t *testing.T, run func(context.Context, *MatchWorker)) {
	h := newTestHarness()
	h.service.folderRepo = &fakeWorkerFolderRepo{folders: map[int]*models.MediaFolder{10: {ID: 10, Type: "series", Enabled: true, Paths: []string{"/tv"}}}}
	files := []*models.MediaFile{{ID: 1, MediaFolderID: 10, FilePath: "/tv/Show/Season 1/Show.S01E02.mkv", ObservedRootPath: "/tv/Show"}}
	h.fileRepo.setGroupFiles(10, 1, "show", files...)
	h.service.hooks.process = func(context.Context, ProcessRequest) (*ProcessResult, error) {
		return nil, nil
	}
	job := models.SeriesRootMatchJob{MediaFolderID: 10, ObservedRootPath: "/tv/Show", SampleFilePath: files[0].FilePath}
	worker := NewMatchWorker(h.service, h.fileRepo, 1, 1, 0)
	worker.SetSeriesRootClaimer(newFakeSeriesQueueRepo(job), true)
	recorder := &fakeAvailabilityRecorder{}
	worker.SetAvailabilityDetector(recorder)

	run(t.Context(), worker)

	want := []availabilityCall{{10, false, []string{"/tv/Show"}, notifications.AvailabilityKinds{Episodes: true}}}
	if fmt.Sprint(recorder.calls) != fmt.Sprint(want) {
		t.Fatalf("availability recorded = %+v, want %+v", recorder.calls, want)
	}
}
