package metadata

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/models"
)

func TestSharedSeriesChoice(t *testing.T) {
	h := newTestHarness()
	remote := &searchMetadataProvider{slug: "tvdb"}
	league := &searchMetadataProvider{slug: "league"}
	expires := time.Now().Add(time.Hour)
	h.service.chainCache = map[string]chainCacheEntry{
		"1:series": {providers: []Provider{remote}, expiresAt: expires},
		"2:series": {providers: []Provider{league}, expiresAt: expires},
	}
	repo := newFakeProviderIDRepo()
	h.service.providerIDRepo = repo
	tv := &models.MediaItem{ContentID: "series-tvdb-11", Type: "series", TvdbID: "11"}
	repo.byContentID[tv.ContentID] = []*models.MediaItemProviderID{{Provider: "league", ProviderID: "7"}, {Provider: "external", ProviderID: "42"}}
	folders := []int{1, 2}
	ids := map[string]string{"league": "7", "external": "42"}
	league.metadataResult = &MetadataResult{HasMetadata: true, Title: "Races", ProviderIDs: ids}
	target, err := h.service.PrepareSeriesMatch(t.Context(), tv, 2, folders, ids)
	if err != nil || target == nil || target.Provider != "league" || target.RelatedIDs["external"] != "42" || target.ContentID != "" {
		t.Fatalf("league target = %+v, %v", target, err)
	}
	if target, err = h.service.PrepareSeriesMatch(t.Context(), tv, 1, folders, map[string]string{"tvdb": "11"}); err != nil || target != nil {
		t.Fatalf("same show needs no split: %+v, %v", target, err)
	}

	league.metadataResult.ProviderIDs = map[string]string{"league": "7", "tvdb": "22"}
	if target, err = h.service.PrepareSeriesMatch(t.Context(), tv, 2, folders, ids); err != nil || target == nil || target.VerifiedIDs["tvdb"] != "22" || target.ContentID != "series-tvdb-22" {
		t.Fatalf("missing search anchor on detail = %+v, %v", target, err)
	}
	ids["tvdb"] = "22"
	if target, err = h.service.PrepareSeriesMatch(t.Context(), tv, 2, folders, ids); err != nil || target == nil || target.ContentID != "series-tvdb-22" || target.Provider != "league" {
		t.Fatalf("league with TVDB reference = %+v, %v", target, err)
	}

	// A shared specialist may confirm a TV ID in detail, but a new league
	// alone cannot safely correct one library or edit the shared item.
	h.service.chainCache["1:series"] = h.service.chainCache["2:series"]
	other := map[string]string{"league": "8"}
	league.metadataResult.ProviderIDs = other
	if target, err = h.service.PrepareSeriesMatch(t.Context(), tv, 2, folders, other); err == nil || target != nil {
		t.Errorf("ambiguous correction reached shared Identify: %+v, %v", target, err)
	}
	league.metadataResult.ProviderIDs = map[string]string{"league": "8", "tvdb": "22"}
	if target, err = h.service.PrepareSeriesMatch(t.Context(), tv, 2, folders, other); err != nil || target == nil || target.ContentID != "series-tvdb-22" || target.Provider != "" {
		t.Errorf("verified TV ID should separate without taking the shared claim: %+v, %v", target, err)
	}
}

func TestDelegatedMatchRefresh(t *testing.T) {
	h := newTestHarness()
	debts := newFakeRefreshDebtRepo()
	h.service.refreshDebtRepo = debts
	scope := access.MetadataCurationScope{LibraryIDs: []int{2}}
	ctx := access.WithMetadataCurationScope(t.Context(), scope)
	ctx = access.WithMetadataCurationAuthorizer(ctx, scope.Authorizer())
	started := make(chan struct{})
	h.service.hooks.process = func(ctx context.Context, req ProcessRequest) (*ProcessResult, error) {
		defer close(started)
		// Another library joined the destination after the move.
		err := access.AuthorizeMetadataCurationLibraries(ctx, []int{2, 3})
		if req.FolderID != "2" || !errors.Is(err, access.ErrMetadataCurationScope) {
			t.Errorf("retry lost the selected library or curator scope: folder %q, %v", req.FolderID, err)
		}
		return nil, access.ErrMetadataCurationScope
	}
	h.service.RequestMatchRefresh(ctx, "saved", 2)
	waitForProcess(t, started)
	waitForOnDemandIdle(t, h.service)
	if _, err := debts.Get(ctx, "saved"); !errors.Is(err, ErrRefreshDebtNotFound) {
		t.Errorf("curator retry created automatic work: %v", err)
	}
}
