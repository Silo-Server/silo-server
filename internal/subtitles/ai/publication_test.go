package ai

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/subtitles"
)

type failingPublicationStore struct {
	*recordingSubtitleStore
	failure error
}

func (s failingPublicationStore) StoreSubtitle(_ context.Context, req subtitles.StoreSubtitleRequest) (*subtitles.DownloadedSubtitle, error) {
	s.stored = append(s.stored, req)
	return nil, s.failure
}
func TestPublicationFailureDoesNotAnnounceReadyOrComplete(t *testing.T) {
	for _, failure := range []error{subtitles.ErrAIJobInactive, fmt.Errorf("commit reply lost: %w", subtitles.ErrAIPublicationUncertain), errors.New("publication failed before commit")} {
		for _, kind := range []JobKind{JobKindTranslate, JobKindTranscribe, JobKindTranscribeTranslate} {
			t.Run(string(kind)+"/"+failure.Error(), func(t *testing.T) {
				repo := &recordingRepo{}
				store := &recordingSubtitleStore{}
				notifier := &recordingNotifier{}
				svc := newRunTranscribeService(repo, &recordingTranslator{}, &chunkedTranscriber{detected: "en", chunks: [][]SubtitleCue{{testCue(0, "synthetic")}}}, store, notifier, Config{})
				svc.store = failingPublicationStore{store, failure}
				job := &Job{ID: 7, MediaFileID: 10, Kind: kind, SourceIndex: -1, TargetLanguage: "fr", SessionID: "synthetic-session"}
				if kind == JobKindTranslate {
					if svc.finishTranslatedTrack(t.Context(), t.Context(), job, []SubtitleCue{testCue(0, "synthetic")}, "translated", "track", true) {
						t.Fatal("unconfirmed publication succeeded")
					}
				} else {
					svc.runTranscribe(t.Context(), job)
				}
				if len(store.stored) != 1 || store.stored[0].Publication == nil || store.stored[0].Publication.JobID != job.ID {
					t.Fatal("output did not require job publication fence")
				}
				if complete := store.stored[0].Publication.Complete; complete != (kind != JobKindTranscribeTranslate) {
					t.Fatalf("complete=%v for %s", complete, kind)
				}
				if (errors.Is(failure, subtitles.ErrAIJobInactive) || errors.Is(failure, subtitles.ErrAIPublicationUncertain)) && len(repo.failures) != 0 {
					t.Fatal("inactive publisher attempted another terminal transition")
				}
				for _, event := range notifier.events {
					if (errors.Is(failure, subtitles.ErrAIJobInactive) || errors.Is(failure, subtitles.ErrAIPublicationUncertain)) && event.kind == "failed" {
						t.Fatal("inactive publisher announced a new failure")
					}
					if event.kind == "completed" || strings.HasPrefix(event.kind, "ready:") {
						t.Fatalf("unconfirmed output announced: %s", event.kind)
					}
				}
				if len(repo.completed) != 0 {
					t.Fatal("standalone job completion bypassed publication")
				}
			})
		}
	}
}

type cancelAtPublication struct {
	*recordingSubtitleStore
	service *Service
}

func (s cancelAtPublication) StoreSubtitle(ctx context.Context, req subtitles.StoreSubtitleRequest) (*subtitles.DownloadedSubtitle, error) {
	if err := s.service.Cancel(ctx, req.Publication.JobID); err != nil {
		return nil, err
	}
	return nil, subtitles.ErrAIJobInactive
}

// The provider can finish successfully just as another node cancels the job.
// The player has already selected the temporary track and needs its terminal
// event even though the worker cannot publish or change the stored outcome.
func TestLiveCancellationBeforePublication(t *testing.T) {
	repo := &recordingRepo{}
	store := &recordingSubtitleStore{}
	live := &recordingNotifier{}
	provider := &chunkedTranscriber{detected: "en", chunks: [][]SubtitleCue{{testCue(0, "synthetic")}}}
	svc := newRunTranscribeService(repo, nil, provider, store, nil, Config{})
	job := &Job{ID: 7, MediaFileID: 10, Kind: JobKindTranscribe, SourceIndex: -1,
		Status: JobStatusRunning, SessionID: "synthetic-session", LiveNotifier: live}
	other := &cancelRepository{JobRepository: repo, job: &Job{ID: job.ID, Status: JobStatusRunning}}
	svc.repo = other
	svc.store = cancelAtPublication{store, svc}
	svc.run(t.Context(), job)

	if other.transitions != 1 || len(live.events) != 3 || live.events[0].kind != "started" ||
		live.events[1].kind != "cues" || live.events[2].kind != "failed" || live.events[2].message != failureCancelled {
		t.Fatalf("terminal transitions = %d, live events = %+v", other.transitions, live.events)
	}
}
