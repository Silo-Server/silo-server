package extrastills

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/chapterthumbs"
	"github.com/Silo-Server/silo-server/internal/mediaartifact"
	"github.com/Silo-Server/silo-server/internal/models"
)

type stubPosterStore struct {
	pending []catalog.PendingFramePoster
	saved   []string
}

func (s *stubPosterStore) ClearStaleFramePosters(context.Context) (int64, error) { return 0, nil }
func (s *stubPosterStore) ListPendingFramePosters(context.Context, mediaartifact.Key, int) ([]catalog.PendingFramePoster, error) {
	return s.pending, nil
}
func (s *stubPosterStore) SetFramePosterIfSource(_ context.Context, contentID, _, _, _, _ string) (bool, error) {
	s.saved = append(s.saved, contentID)
	return true, nil
}

type stubFileLoader struct{}

func (stubFileLoader) GetByID(_ context.Context, id int) (*models.MediaFile, error) {
	return &models.MediaFile{ID: id}, nil
}

type stubHDRFrames struct {
	hdrIDs map[int]bool
	tried  []int
}

func (f *stubHDRFrames) ExtractStill(_ context.Context, file *models.MediaFile, _ float64) ([]byte, error) {
	f.tried = append(f.tried, file.ID)
	if f.hdrIDs[file.ID] {
		return nil, fmt.Errorf("hdr_policy_disabled: %w", chapterthumbs.ErrHDRDisabled)
	}
	return nil, errors.New("unexpected sdr extraction")
}

type stubPosterFailures struct {
	recorded []int
	failures []mediaartifact.Failure
}

func (f *stubPosterFailures) Upsert(context.Context, mediaartifact.Artifact) error { return nil }
func (f *stubPosterFailures) RecordFailure(_ context.Context, failure mediaartifact.Failure) error {
	f.recorded = append(f.recorded, failure.MediaFileID)
	f.failures = append(f.failures, failure)
	return nil
}

// Skipping HDR movies while playback.chapter_thumbnail_hdr_policy is disabled
// must not trip the consecutive-failure cutoff and starve SDR movies in the
// same pass.
func TestPosterPassHDRDisabledDoesNotAbortPass(t *testing.T) {
	store := &stubPosterStore{
		pending: []catalog.PendingFramePoster{
			{ContentID: "hdr-1", FileID: 1, Duration: 600},
			{ContentID: "hdr-2", FileID: 2, Duration: 600},
			{ContentID: "hdr-3", FileID: 3, Duration: 600},
			{ContentID: "sdr-4", FileID: 4, Duration: 600},
		},
	}
	frames := &stubHDRFrames{hdrIDs: map[int]bool{1: true, 2: true, 3: true}}
	failures := &stubPosterFailures{}
	pass := &posterPass{items: store, files: stubFileLoader{}, frames: frames, failures: failures}

	if _, err := pass.run(t.Context(), 10); err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if len(frames.tried) != 4 || frames.tried[3] != 4 {
		t.Fatalf("tried = %v, want SDR movie 4 reached after 3 HDR-disabled skips", frames.tried)
	}
	if len(failures.recorded) != 4 {
		t.Fatalf("recorded failures = %v, want all 4 recorded for backoff", failures.recorded)
	}
}

// An HDR-disabled skip checks catalog metadata without touching storage, so it
// must neither increment nor reset the consecutive-failure count that stops a
// pass when a media share is offline.
func TestPosterPassHDRDisabledPreservesFailureStreak(t *testing.T) {
	store := &stubPosterStore{
		pending: []catalog.PendingFramePoster{
			{ContentID: "sdr-1", FileID: 1, Duration: 600},
			{ContentID: "sdr-2", FileID: 2, Duration: 600},
			{ContentID: "hdr-3", FileID: 3, Duration: 600},
			{ContentID: "sdr-4", FileID: 4, Duration: 600},
			{ContentID: "sdr-5", FileID: 5, Duration: 600},
		},
	}
	frames := &stubHDRFrames{hdrIDs: map[int]bool{3: true}}
	failures := &stubPosterFailures{}
	pass := &posterPass{items: store, files: stubFileLoader{}, frames: frames, failures: failures}

	if _, err := pass.run(t.Context(), 10); err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if len(frames.tried) != 4 || frames.tried[3] != 4 {
		t.Fatalf("tried = %v, want pass to stop after 3 real SDR failures across the HDR skip (without trying movie 5)", frames.tried)
	}
}

// An HDR-disabled skip is a setting, not a failure of the file: recording it
// must neither grow the frame-poster backoff toward a week, so HDR movies
// wait days for posters after the policy is enabled again, nor erase the
// file's earlier failure count.
func TestPosterPassHDRDisabledDoesNotEscalateBackoff(t *testing.T) {
	store := &stubPosterStore{pending: []catalog.PendingFramePoster{{ContentID: "hdr-1", FileID: 1, Duration: 600}}}
	failures := &stubPosterFailures{}
	pass := &posterPass{items: store, files: stubFileLoader{}, frames: &stubHDRFrames{hdrIDs: map[int]bool{1: true}}, failures: failures}

	if _, err := pass.run(t.Context(), 10); err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if len(failures.failures) != 1 {
		t.Fatalf("recorded failures = %d, want 1", len(failures.failures))
	}
	now := time.Now()
	skip := failures.failures[0]
	skip.At = now
	expired := now.Add(-time.Minute)
	previous := &mediaartifact.Artifact{
		Key: framePosterKey, Identity: skip.Identity, Status: mediaartifact.StatusFailed,
		FailureCount: 5, RetryAfter: &expired, RecordedBy: framePosterRecorder,
	}
	count, retryAfter := mediaartifact.NextFailure(previous, skip)
	if count != previous.FailureCount || retryAfter.After(now.Add(retryDelay)) {
		t.Fatalf("NextFailure() = %d, retry in %s; want the count kept at %d and a retry within %s",
			count, retryAfter.Sub(now), previous.FailureCount, retryDelay)
	}
}
