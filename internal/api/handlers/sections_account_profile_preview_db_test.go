package handlers

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/sections"
)

// itemPreviewFetcher answers every preview with its items.
type itemPreviewFetcher []*models.MediaItem

func (f itemPreviewFetcher) FetchOne(_ context.Context, resolved sections.ResolvedSection, _ *int, _ []int, _ int, _ string, _ catalog.AccessFilter) (sections.SectionWithItems, error) {
	return sections.SectionWithItems{ResolvedSection: resolved, Items: f, TotalCount: len(f)}, nil
}

// The preview of another account's profile shows its cards in that
// profile's metadata language, never the administrator's. It catches a
// preview that returns the stored text, and one that localizes for the
// request's own scope.
func TestPreviewAccountProfileSectionLocalizesForTheProfileDB(t *testing.T) {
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
	id := fmt.Sprintf("preview-localize-%d", time.Now().UnixNano())
	if _, err := pool.Exec(ctx, `INSERT INTO media_items(content_id,type,title,default_metadata_language,status,genres) VALUES($1,'movie','Base Title','en','released','{}')`, id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id=$1`, id) })
	if err := catalog.NewMediaItemLocalizationRepository(pool).Upsert(ctx, &models.MediaItemLocalization{ContentID: id, Language: "de", Title: "Lokaler Titel"}); err != nil {
		t.Fatal(err)
	}

	family := newAccountProfileStore(t, "family", "p-kid")
	h := &SectionHandler{
		StoreProvider:  accountStores{7: family},
		previewFetcher: itemPreviewFetcher{{ContentID: id, Type: "movie", Title: "Base Title", DefaultMetadataLanguage: "en"}},
		DetailSvc:      catalog.NewDetailService(catalog.NewItemRepository(pool), catalog.NewEpisodeRepository(pool), catalog.NewSeasonRepository(pool), catalog.NewPersonRepository(pool), nil),
	}
	q := SectionOverridesQuery{UserID: 7, ProfileID: "p-kid"}
	title := func(adminLanguage, profileLanguage string) string {
		t.Helper()
		adminCtx := access.SetScope(adminContext(), access.Scope{UserID: 1, ProfileID: "p-admin", PreferredMetadataLanguage: adminLanguage})
		viewer := access.Scope{UserID: 7, ProfileID: "p-kid", PreferredMetadataLanguage: profileLanguage}
		got, err := h.PreviewAccountProfileSection(adminCtx, q, viewer, AdminSectionPreviewRequest{SectionType: string(sections.SectionRecentlyAdded)})
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Items) != 1 {
			t.Fatalf("preview items = %d, want 1", len(got.Items))
		}
		return got.Items[0].Title
	}

	if got := title("", "de"); got != "Lokaler Titel" {
		t.Errorf("profile reading German: title %q, want the German title", got)
	}
	if got := title("de", ""); got != "Base Title" {
		t.Errorf("profile with no language under a German administrator: title %q, want the stored title", got)
	}
}
