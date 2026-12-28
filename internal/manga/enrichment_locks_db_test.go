package manga

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
)

// lockingMangaProvider runs edit before it answers, as an admin's edit saved
// during the provider call would.
type lockingMangaProvider struct {
	result *metadata.MetadataResult
	edit   func()
}

func (p *lockingMangaProvider) Slug() string { return "anilist" }
func (p *lockingMangaProvider) Name() string { return "anilist" }

func (p *lockingMangaProvider) Search(context.Context, metadata.SearchQuery) ([]metadata.SearchResult, error) {
	return nil, nil
}

func (p *lockingMangaProvider) GetMetadata(context.Context, metadata.MetadataRequest) (*metadata.MetadataResult, error) {
	p.edit()
	return p.result, nil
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
		result: &metadata.MetadataResult{
			HasMetadata: true, Overview: "Provider overview", Tagline: "Provider tagline",
			Year: 1999, ReleaseDate: "1999-01-02", ShowStatus: "Completed",
			Genres: []string{"Provider Genre"}, Studios: []string{"Provider Press"},
			PosterPath: "https://example.test/provider.jpg", BackdropPath: "https://example.test/provider-wide.jpg",
			People: []models.ItemPerson{{Person: models.Person{Name: providerAuthor}, Kind: models.PersonKindAuthor}},
		},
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
	item := enrichmentItemRow{ContentID: contentID, Title: "Series"}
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
	want := `Admin overview|Admin tagline|2020|no date|Completed|{"Admin Genre"}|{"Provider Press"}|https://example.test/admin.jpg|https://example.test/admin-wide.jpg|` + adminAuthor
	if got != want {
		t.Fatalf("after enrichment:\n got %s\nwant %s", got, want)
	}
}
