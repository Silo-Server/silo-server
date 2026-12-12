package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
)

type curationFollowUp struct {
	MatchMetadataService
	contexts chan error
}

func (s *curationFollowUp) SearchAndNormalize(context.Context, metadata.SearchQuery, int) ([]metadata.MatchCandidate, error) {
	return nil, errors.New("provider transport disabled")
}

func (s *curationFollowUp) Process(ctx context.Context, _ metadata.ProcessRequest) (*metadata.ProcessResult, error) {
	err := access.AuthorizeMetadataCurationLibraries(ctx, []int{2})
	s.contexts <- err
	return nil, err
}

func TestCurationScopeDetachedSplitRetainsAuthority(t *testing.T) {
	origin, cancel := context.WithCancel(access.WithMetadataCurationAuthorizer(t.Context(), func(context.Context, []int) error { return access.ErrMetadataCurationScope }))
	cancel()
	stub := &curationFollowUp{contexts: make(chan error, 1)}
	h := &AdminSplitHandler{metadata: stub}
	h.runPostSplitFollowUps(origin, "synthetic-source", splitTarget{contentID: "synthetic-target", providerIDs: map[string]string{"tmdb": "4242"}}, nil)
	select {
	case err := <-stub.contexts:
		if !errors.Is(err, access.ErrMetadataCurationScope) {
			t.Fatalf("detached follow-up lost authority or inherited cancellation: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("follow-up did not execute")
	}
}

type curationRefusingMerger struct{}

func (curationRefusingMerger) MergeItems(context.Context, string, string) error {
	return fmt.Errorf("transaction refused: %w", access.ErrMetadataCurationScope)
}

func TestCurationScopeRefusalUsesForbidden(t *testing.T) {
	match := NewAdminMatchHandler(
		&fakeMatchItemLookup{items: map[string]*models.MediaItem{"synthetic": {ContentID: "synthetic", Type: "movie"}}},
		&fakeMatchFolderLookup{folders: map[string]int{"synthetic": 1}},
		&fakeMatchMetadataService{processErr: fmt.Errorf("sink refused: %w", access.ErrMetadataCurationScope)},
	)
	_, matchErr := match.ApplyAdminItemMatch(t.Context(), "synthetic", AdminMatchApplyRequest{ProviderIDs: map[string]string{"tmdb": "4242"}})
	merge := &AdminSplitHandler{merger: curationRefusingMerger{}}
	_, mergeErr := merge.MergeAdminItem(t.Context(), "synthetic", "synthetic-target")
	for _, err := range []error{matchErr, mergeErr} {
		api, ok := errors.AsType[*APIError](err)
		if !ok || api.Status != http.StatusForbidden || api.Code != "forbidden" {
			t.Fatalf("policy refusal = %v", err)
		}
	}
}

type itemChangedRecorder struct{ ids chan string }

func (r *itemChangedRecorder) Publish(_ context.Context, _ string, event cache.Event) error {
	if event.Type == cache.EventCatalogItemChanged {
		r.ids <- event.Payload
	}
	return nil
}
func (*itemChangedRecorder) Subscribe(context.Context, string, cache.EventHandler) error { return nil }
func (*itemChangedRecorder) Close() error                                                { return nil }

// An identify that rebinds the split target onto an existing item writes the
// metadata there, so home rows that list that item must be told too.
func TestSplitFollowUpPublishesIdentifiedItem(t *testing.T) {
	t.Run("success", func(t *testing.T) { checkSplitPublication(t, nil) })
	t.Run("failure after rebind", func(t *testing.T) {
		checkSplitPublication(t, errors.New("alias write failed after rebind"))
	})
}

func checkSplitPublication(t *testing.T, processErr error) {
	t.Helper()
	bus := &itemChangedRecorder{ids: make(chan string, 8)}
	h := &AdminSplitHandler{
		metadata: &fakeMatchMetadataService{processErr: processErr, processResult: &metadata.ProcessResult{ContentID: "synthetic-existing"}},
		eventBus: bus,
	}
	h.runPostSplitFollowUps(t.Context(), "synthetic-source", splitTarget{contentID: "synthetic-target", providerIDs: map[string]string{"tmdb": "4242"}}, nil)
	want := map[string]bool{"synthetic-source": true, "synthetic-target": true, "synthetic-existing": true}
	for len(want) > 0 {
		select {
		case id := <-bus.ids:
			delete(want, id)
		case <-time.After(5 * time.Second):
			t.Fatalf("follow-up never published %v", want)
		}
	}
}
