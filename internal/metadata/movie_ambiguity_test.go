package metadata

import (
	"context"

	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/naming"
)

type movieAliasProvider struct {
	slug    string
	results map[string][]SearchResult
	err     error
	queries []SearchQuery
}

func (p *movieAliasProvider) Slug() string { return p.slug }
func (p *movieAliasProvider) Name() string { return p.slug }
func (p *movieAliasProvider) Search(_ context.Context, query SearchQuery) ([]SearchResult, error) {
	p.queries = append(p.queries, query)
	return p.results[query.Title], p.err
}

func movieAliasResult(title, tmdb string) SearchResult {
	return SearchResult{Name: title, Year: 2020, Provider: "tmdb", ProviderIDs: map[string]string{"tmdb": tmdb}}
}

func newMovieAliasHarness(t *testing.T) (*testHarness, *models.MediaFile, *movieAliasProvider) {
	t.Helper()
	h := newTestHarness()
	h.service.folderRepo = &fakeWorkerFolderRepo{folders: map[int]*models.MediaFolder{10: {
		ID: 10, Type: "movies", Enabled: true, Paths: []string{"/movies"}, MetadataLanguage: "en",
	}}}
	path := "/movies/Lantern Voyage (2020)/Another Story (2020).mkv"
	identity := naming.InferGroupIdentity(path, "movies", naming.NewRootInference("movies", "/movies").Add(path))
	if identity.State != "ambiguous" {
		t.Fatalf("fixture must have a title conflict: %+v", identity)
	}
	file := &models.MediaFile{ID: 1, MediaFolderID: 10, FilePath: path,
		CanonicalRootPath: identity.ObservedRootPath, ObservedRootPath: identity.ObservedRootPath,
		GroupKeyVersion: identity.GroupKeyVersion, ContentGroupKey: identity.ContentGroupKey,
		BaseType: "movie", BaseTitle: identity.BaseTitle, BaseYear: identity.BaseYear}
	h.scannedGroupRepo.setGroup(&models.ScannedMediaGroup{MediaFolderID: 10,
		GroupKeyVersion: file.GroupKeyVersion, ContentGroupKey: file.ContentGroupKey,
		BaseTitle: file.BaseTitle, BaseYear: file.BaseYear, InferredType: "movie", State: "ambiguous",
		SampleObservedRootPath: file.ObservedRootPath})
	h.fileRepo.setGroupFiles(10, file.GroupKeyVersion, file.ContentGroupKey, file)
	provider := &movieAliasProvider{slug: "tmdb", results: map[string][]SearchResult{
		"Lantern Voyage": {movieAliasResult("Lantern Voyage", "123")},
		"Another Story":  {movieAliasResult("Another Story", "123")},
	}}
	h.service.chainCache = map[string]chainCacheEntry{"10:movie": {providers: []Provider{provider}, expiresAt: time.Now().Add(time.Hour)}}
	return h, file, provider
}

func TestMovieTitleAmbiguityPreservesExistingProviderConflicts(t *testing.T) {
	for _, claim := range []string{"file", "group", "root", "durable", "disjoint identity", "unverifiable matched identity"} {
		t.Run(claim, func(t *testing.T) {
			h, file, _ := newMovieAliasHarness(t)
			item := &models.MediaItem{ContentID: "existing", Title: "Lantern Voyage", Type: "movie", Status: "matched", TmdbID: "456"}
			h.itemRepo.items[item.ContentID] = item
			switch claim {
			case "file", "durable", "disjoint identity", "unverifiable matched identity":
				file.ContentID = item.ContentID
				h.fileRepo.setGroupFiles(10, file.GroupKeyVersion, file.ContentGroupKey, file)
				if claim == "durable" {
					item.TmdbID = ""
					repo := newFakeProviderIDRepo()
					repo.byContentID[item.ContentID] = []*models.MediaItemProviderID{{ContentID: item.ContentID, Provider: "tmdb", ProviderID: "456"}}
					h.service.providerIDRepo = repo
				}
				if claim == "disjoint identity" {
					item.TmdbID = ""
					item.ImdbID = "tt7654321"
				}
				if claim == "unverifiable matched identity" {
					item.TmdbID = ""
				}
			case "group":
				if err := h.groupClaimRepo.ClaimGroup(t.Context(), 10, file.GroupKeyVersion, file.ContentGroupKey, item.ContentID); err != nil {
					t.Fatal(err)
				}
			case "root":
				if err := h.rootClaimRepo.ClaimRoot(t.Context(), 10, file.CanonicalRootPath, item.ContentID); err != nil {
					t.Fatal(err)
				}
			}
			result, err := h.service.createOrFindSkeleton(t.Context(), file, 10, "/movies")
			if err != nil || result.ItemStatus != "ambiguous" || result.TmdbID != "" || h.itemRepo.items[item.ContentID].TmdbID != item.TmdbID {
				t.Fatalf("existing identity conflict overridden: result=%+v err=%v", result, err)
			}
		})
	}
}
