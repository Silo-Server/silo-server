package metadata

import (
	"testing"
	"time"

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

	// A cross-reference on a different show must not receive the files or history.
	other := &models.MediaItem{ContentID: "series-tvdb-44", Type: "series", TvdbID: "44", TmdbID: "33", Status: "matched"}
	h.itemRepo.items[other.ContentID] = other
	repo.byContentID[other.ContentID] = []*models.MediaItemProviderID{{Provider: "tmdb", ProviderID: "33"}}
	choice := map[string]string{"tvdb": "22", "tmdb": "33"}
	if target, err = h.service.PrepareSeriesMatch(t.Context(), tv, 1, folders, choice); err == nil || target != nil {
		t.Fatalf("unconfirmed result allowed split: %+v, %v", target, err)
	}
	remote.metadataResult = &MetadataResult{HasMetadata: true, Title: "Documentary", ProviderIDs: choice}
	if target, err = h.service.PrepareSeriesMatch(t.Context(), tv, 1, folders, choice); err != nil || target == nil || target.ContentID != "series-tvdb-22" || target.Existing {
		t.Fatalf("conflicting cross ID chose %+v, %v", target, err)
	}
}
