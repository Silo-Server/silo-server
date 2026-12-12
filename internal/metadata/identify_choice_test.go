package metadata

import (
	"context"
	"errors"
	"maps"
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

func TestSharedSeriesConflictingSpecialistIDs(t *testing.T) {
	h := newTestHarness()
	item := &models.MediaItem{Type: "series", ContentID: "local-shared"}
	repo := newFakeProviderIDRepo()
	h.service.providerIDRepo = repo
	repo.byContentID[item.ContentID] = []*models.MediaItemProviderID{{Provider: "external", ProviderID: "42"}, {Provider: "league", ProviderID: "7"}}
	first := &searchMetadataProvider{slug: "external", metadataResult: &MetadataResult{HasMetadata: true, Title: "Races", ProviderIDs: map[string]string{"external": "42"}}}
	expires := time.Now().Add(time.Hour)
	h.service.chainCache = map[string]chainCacheEntry{
		"1:series": {providers: []Provider{first, &searchMetadataProvider{slug: "league"}}, expiresAt: expires},
		"2:series": {expiresAt: expires},
	}
	for _, league := range []string{"7", "8"} {
		ids := map[string]string{"external": "42", "league": league}
		target, err := h.service.PrepareSeriesMatch(t.Context(), item, 1, []int{1, 2}, ids)
		if league == "7" && (err != nil || target != nil) {
			t.Fatalf("confirmation should keep sharing: %+v, %v", target, err)
		}
		if league == "8" && !errors.Is(err, ErrAmbiguousSeriesMatch) {
			t.Fatalf("one matching ID hid a conflicting league: %+v, %v", target, err)
		}
	}
}

func TestSharedSeriesChoiceChecksDetailOwner(t *testing.T) {
	h := newTestHarness()
	remote := &searchMetadataProvider{slug: "tvdb"}
	h.service.chainCache = map[string]chainCacheEntry{
		"1:series": {providers: []Provider{remote}, expiresAt: time.Now().Add(time.Hour)},
	}
	repo := newFakeProviderIDRepo()
	h.service.providerIDRepo = repo
	tv := &models.MediaItem{ContentID: "series-tvdb-11", Type: "series", TvdbID: "11"}
	folders := []int{1, 2}
	// A cross-reference on a different show must not receive the files or history.
	other := &models.MediaItem{ContentID: "series-tvdb-44", Type: "series", TvdbID: "44", TmdbID: "33", Status: "matched"}
	h.itemRepo.items[other.ContentID] = other
	repo.byContentID[other.ContentID] = []*models.MediaItemProviderID{{Provider: "tmdb", ProviderID: "33"}}
	choice := map[string]string{"tvdb": "22", "tmdb": "33"}
	target, err := h.service.PrepareSeriesMatch(t.Context(), tv, 1, folders, choice)
	if err == nil || target != nil {
		t.Fatalf("unconfirmed result allowed split: %+v, %v", target, err)
	}
	remote.metadataResult = &MetadataResult{HasMetadata: true, Title: "Documentary", ProviderIDs: choice}
	if target, err = h.service.PrepareSeriesMatch(t.Context(), tv, 1, folders, choice); err != nil || target == nil || target.ContentID != "series-tvdb-22" || target.Existing {
		t.Fatalf("conflicting cross ID chose %+v, %v", target, err)
	}

	unmatched := &models.MediaItem{ContentID: "local-unmatched", Type: "series"}
	if target, err = h.service.PrepareSeriesMatch(t.Context(), unmatched, 1, folders, choice); err != nil || target == nil || target.ContentID != "series-tvdb-22" {
		t.Fatalf("first match should affect only the selected library: %+v, %v", target, err)
	}

	// TMDB search can omit the stronger TVDB ID until the detail lookup.
	remote.slug = "tmdb"
	search := map[string]string{"tmdb": "33"}
	target, err = h.service.PrepareSeriesMatch(t.Context(), tv, 1, folders, search)
	if err != nil || target == nil || target.Existing || target.ContentID != "series-tvdb-22" || target.VerifiedIDs["tvdb"] != "22" || target.VerifiedIDs["tmdb"] != "33" {
		t.Fatalf("TMDB detail conflicts with existing owner: %+v, %v", target, err)
	}
	remote.metadataResult.ProviderIDs = map[string]string{"tmdb": "33", "tvdb": "11"}
	if target, err = h.service.PrepareSeriesMatch(t.Context(), tv, 1, folders, search); err != nil || target != nil {
		t.Fatalf("TMDB detail confirms the shared series: %+v, %v", target, err)
	}
}

func TestSeriesMatchLookupIDs(t *testing.T) {
	for _, tc := range []struct {
		name, provider, want string
		search, detail       map[string]string
	}{
		{"unconfirmed TVDB", "tmdb", "series-tmdb-33", map[string]string{"tmdb": "33", "tvdb": "22"}, map[string]string{"tmdb": "33"}},
		{"IMDb via TMDB", "tmdb", "series-tmdb-33", map[string]string{"imdb": "tt1234567"}, map[string]string{"tmdb": "33", "imdb": "tt1234567"}},
		{"shared specialist", "league", "series-tvdb-22", map[string]string{"league": "7", "tvdb": "22"}, map[string]string{"league": "7", "tvdb": "22"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness()
			p := &searchMetadataProvider{slug: tc.provider, metadataResult: &MetadataResult{HasMetadata: true, Title: "Other", ProviderIDs: tc.detail}}
			entry := chainCacheEntry{providers: []Provider{p}, expiresAt: time.Now().Add(time.Hour)}
			if tc.provider == "league" {
				tvdb := &searchMetadataProvider{slug: "tvdb", metadataResult: &MetadataResult{HasMetadata: true, Title: "Other", ProviderIDs: map[string]string{"tvdb": "22"}}}
				entry.providers = []Provider{tvdb, p}
			}
			h.service.chainCache = map[string]chainCacheEntry{"1:series": entry, "2:series": entry}
			src := &models.MediaItem{ContentID: "series-tvdb-11", Type: "series", TvdbID: "11"}
			target, err := h.service.PrepareSeriesMatch(t.Context(), src, 1, []int{1, 2}, tc.search)
			if err != nil || target == nil || target.ContentID != tc.want || target.Provider != "" || !maps.Equal(target.VerifiedIDs, tc.detail) {
				t.Fatalf("verified match = %+v, error %v", target, err)
			}
		})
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
