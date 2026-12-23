package manga

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
)

type fakeMangaMetadataProvider struct {
	slug      string
	results   []metadata.SearchResult
	searchErr error
	result    *metadata.MetadataResult
	getErr    error
}

func (f *fakeMangaMetadataProvider) Slug() string { return f.slug }
func (f *fakeMangaMetadataProvider) Name() string { return f.slug }
func (f *fakeMangaMetadataProvider) Search(context.Context, metadata.SearchQuery) ([]metadata.SearchResult, error) {
	return f.results, f.searchErr
}
func (f *fakeMangaMetadataProvider) GetMetadata(context.Context, metadata.MetadataRequest) (*metadata.MetadataResult, error) {
	return f.result, f.getErr
}

func TestMangaEnrichmentBackoffPreservesRetryableFailures(t *testing.T) {
	step, ceiling := mangaEnrichmentBackoff(metadata.ProviderErrorTransient, 0)
	if step != 15*time.Minute || ceiling != 6*time.Hour {
		t.Fatalf("transient backoff = (%v, %v), want (15m, 6h)", step, ceiling)
	}

	step, ceiling = mangaEnrichmentBackoff(metadata.ProviderErrorRateLimited, 2*time.Hour)
	if step != 2*time.Hour || ceiling != 24*time.Hour {
		t.Fatalf("rate-limit backoff = (%v, %v), want (2h, 24h)", step, ceiling)
	}

	step, ceiling = mangaEnrichmentBackoff(metadata.ProviderErrorPermanent, 0)
	if step != 0 || ceiling != 0 {
		t.Fatalf("permanent backoff = (%v, %v), want no cooldown before the bounded cap", step, ceiling)
	}
}

// The scanner stamps every series with a manga_series ID. Counted as a match, it
// would skip the search, and no new series would ever find its metadata.
func TestFindMangaSearchesUntilAProviderMatched(t *testing.T) {
	for stored, wantSearch := range map[string]bool{"manga_series": true, "mangadex": false} {
		provider := &fakeMangaMetadataProvider{slug: "anilist",
			results: []metadata.SearchResult{{Name: "Raw Stream", ProviderIDs: map[string]string{"anilist": "1"}}}}
		found := findManga(t.Context(), enrichmentItemRow{ContentID: "c1", Title: "Raw Stream", Author: "Someone",
			ProviderIDs: map[string]string{stored: "7"}}, []metadata.Provider{provider}, nil)
		if searched := found.Metadata.ProviderIDs["anilist"] == "1"; searched != wantSearch {
			t.Errorf("series with a stored %s ID: searched = %v, want %v", stored, searched, wantSearch)
		}
	}
}

func TestFindMangaRejectsEachProviderAuthorBeforeMerging(t *testing.T) {
	providers := []metadata.Provider{
		&fakeMangaMetadataProvider{
			slug:    "anilist",
			results: []metadata.SearchResult{{Name: "Shared Title", ProviderIDs: map[string]string{"anilist": "1"}}},
			result: &metadata.MetadataResult{
				HasMetadata: true,
				Overview:    "wrong provider overview",
				People: []models.ItemPerson{{
					Person: models.Person{Name: "Wrong Author"}, Kind: models.PersonKindAuthor,
				}},
			},
		},
		&fakeMangaMetadataProvider{
			slug:    "mangadex",
			results: []metadata.SearchResult{{Name: "Shared Title", ProviderIDs: map[string]string{"mangadex": "2"}}},
			result: &metadata.MetadataResult{
				HasMetadata: true,
				People: []models.ItemPerson{{
					Person: models.Person{Name: "Right Author"}, Kind: models.PersonKindAuthor,
				}},
			},
		},
	}

	found := findManga(context.Background(), enrichmentItemRow{
		ContentID: "shared", Title: "Shared Title", Author: "Right Author",
	}, providers, nil)

	if !found.AuthorMismatch {
		t.Fatal("a provider with a contradictory author did not fail the item closed")
	}
	if found.Metadata.Overview != "" || found.Metadata.HasMetadata {
		t.Fatalf("contradictory provider metadata was merged before validation: %+v", found.Metadata)
	}
}

func TestEnrichWithProvidersRetriesProviderErrorBeforeAuthorMismatch(t *testing.T) {
	providerErr := errors.New("provider unavailable")
	providers := []metadata.Provider{
		&fakeMangaMetadataProvider{slug: "broken", searchErr: providerErr, getErr: providerErr},
		&fakeMangaMetadataProvider{
			slug:    "wrong-author",
			results: []metadata.SearchResult{{Name: "Shared Title", ProviderIDs: map[string]string{"wrong": "1"}}},
			result: &metadata.MetadataResult{
				HasMetadata: true,
				People: []models.ItemPerson{{
					Person: models.Person{Name: "Wrong Author"}, Kind: models.PersonKindAuthor,
				}},
			},
		},
	}

	e := &Enricher{}
	err := e.enrichWithProviders(context.Background(), enrichmentItemRow{
		ContentID: "shared", FolderID: 7, Title: "Shared Title", Author: "Right Author",
	}, providers)
	if !errors.Is(err, providerErr) {
		t.Fatalf("enrichment error = %v, want provider failure to remain retryable", err)
	}
}

// An item with no author has no author check after GetMetadata, so a partial
// title match alone must not give it another book's metadata (#4154).
func TestMangaWithoutAnAuthorNeedsTheWholeTitle(t *testing.T) {
	for _, tc := range []struct {
		name, title, author, candidate string
		matched                        bool
	}{
		{name: "a one-word prefix", candidate: "Raw"},
		{name: "the same title", candidate: "Raw Stream", matched: true},
		{name: "a one-word prefix with an author", author: "Someone", candidate: "Raw", matched: true},
		{name: "a release tag in the folder name", title: "Naruto [Digital]", candidate: "Naruto", matched: true},
		{name: "a longer title behind a release tag", title: "Naruto [Digital]", candidate: "Naruto Gaiden"},
	} {
		if tc.title == "" {
			tc.title = "Raw Stream"
		}
		t.Run(tc.name, func(t *testing.T) {
			providers := []metadata.Provider{&fakeMangaMetadataProvider{
				slug:    "mangadex",
				results: []metadata.SearchResult{{Name: tc.candidate, ProviderIDs: map[string]string{"mangadex": "1"}}},
			}}
			// The admitted provider IDs are what GetMetadata fetches by.
			found := findManga(context.Background(), enrichmentItemRow{
				ContentID: "c1", Title: tc.title, Author: tc.author,
			}, providers, nil)
			if matched := found.Metadata.ProviderIDs["mangadex"] == "1"; matched != tc.matched {
				t.Fatalf("%q for %q (author %q): matched = %v, want %v", tc.candidate, tc.title, tc.author, matched, tc.matched)
			}
		})
	}
}

// lockingMangaProvider runs edit before it answers, as an admin's edit saved
// during the provider call would.
type lockingMangaProvider struct {
	*fakeMangaMetadataProvider
	edit func()
}

func (p *lockingMangaProvider) GetMetadata(ctx context.Context, req metadata.MetadataRequest) (*metadata.MetadataResult, error) {
	p.edit()
	return p.fakeMangaMetadataProvider.GetMetadata(ctx, req)
}

// An edit an admin saves and locks while the providers answer survives both
// the full enrichment write and the one that only fills the backdrop and
// status; fields left unlocked still take the provider's values.
func TestMangaEnrichmentKeepsFieldsLockedDuringProviderCallsDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	items, people := catalog.NewItemRepository(pool), catalog.NewPersonRepository(pool)
	e := &Enricher{pool: pool, itemRepo: items, personRepo: people}

	for _, tt := range []struct {
		name        string
		hasPoster   bool
		wantStudios string
	}{
		{"full", false, `{"Provider Press"}`},
		{"secondary only", true, `{}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			contentID := "manga-lock-" + uuid.NewString()
			adminAuthor, providerAuthor := "Admin "+contentID, "Provider "+contentID
			if _, err := pool.Exec(ctx, `
				INSERT INTO media_items (content_id, type, title, status, genres, studios)
				VALUES ($1, 'manga', 'Series', 'pending', '{}'::text[], '{}'::text[])`, contentID); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, contentID)
				_, _ = pool.Exec(context.Background(), `DELETE FROM people WHERE name = ANY($1)`, []string{adminAuthor, providerAuthor})
			})

			provider := &lockingMangaProvider{
				fakeMangaMetadataProvider: &fakeMangaMetadataProvider{slug: "anilist", result: &metadata.MetadataResult{
					HasMetadata: true, Overview: "Provider overview", Tagline: "Provider tagline",
					Year: 1999, ReleaseDate: "1999-01-02", ShowStatus: "Completed",
					Genres: []string{"Provider Genre"}, Studios: []string{"Provider Press"},
					PosterPath: "https://example.test/provider.jpg", BackdropPath: "https://example.test/provider-wide.jpg",
					People: []models.ItemPerson{{Person: models.Person{Name: providerAuthor}, Kind: models.PersonKindAuthor}},
				}},
				edit: func() {
					if err := items.UpdateMetadata(ctx, contentID, &catalog.MetadataUpdate{
						Overview: new("Admin overview"), Tagline: new("Admin tagline"), Year: new(2020),
						Genres:     new([]string{"Admin Genre"}),
						PosterPath: new("https://example.test/admin.jpg"), BackdropPath: new("https://example.test/admin-wide.jpg"),
						LockedFields: new([]int{
							int(metadata.FieldOverview), int(metadata.FieldReleaseDates), int(metadata.FieldGenres),
							int(metadata.FieldPoster), int(metadata.FieldBackdrop), int(metadata.FieldCrew),
						}),
					}); err != nil {
						t.Fatal(err)
					}
					id, err := people.FindOrCreate(ctx, models.Person{Name: adminAuthor})
					if err != nil {
						t.Fatal(err)
					}
					if err := items.ReplacePeople(ctx, contentID, []models.ItemPerson{{Person: models.Person{ID: id}, Kind: models.PersonKindAuthor}}); err != nil {
						t.Fatal(err)
					}
				},
			}
			item := enrichmentItemRow{ContentID: contentID, Title: "Series", HasPoster: tt.hasPoster}
			if err := e.enrichWithProviders(ctx, item, []metadata.Provider{provider}); err != nil {
				t.Fatal(err)
			}

			var got string
			if err := pool.QueryRow(ctx, `
				SELECT concat_ws('|', overview, tagline, year, COALESCE(release_date::text, 'no date'), show_status, genres::text, studios::text,
					poster_path, backdrop_path,
					(SELECT string_agg(p.name, ',') FROM item_people ip JOIN people p ON p.id = ip.person_id WHERE ip.content_id = mi.content_id))
				FROM media_items mi WHERE content_id = $1`, contentID).Scan(&got); err != nil {
				t.Fatal(err)
			}
			want := `Admin overview|Admin tagline|2020|no date|Completed|{"Admin Genre"}|` + tt.wantStudios +
				`|https://example.test/admin.jpg|https://example.test/admin-wide.jpg|` + adminAuthor
			if got != want {
				t.Fatalf("after enrichment:\n got %s\nwant %s", got, want)
			}
		})
	}
}
