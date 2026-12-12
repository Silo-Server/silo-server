package catalog

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

type aliasRow struct{ Title, Language, Kind, Provider, Snapshot string }

func listAliasRows(t *testing.T, pool *pgxpool.Pool, contentID string) []aliasRow {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT title, language, kind, provider, COALESCE(snapshot_language, '<null>')
		FROM media_item_aliases WHERE content_id = $1 ORDER BY provider, title`, contentID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []aliasRow
	for rows.Next() {
		var r aliasRow
		if err := rows.Scan(&r.Title, &r.Language, &r.Kind, &r.Provider, &r.Snapshot); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// The set-based alias write keeps the contract of the per-row upserts it
// replaced: a complete response replaces its scope and adopts only the legacy
// rows that scope owns, a partial one merges, the last alias for a key wins,
// and an alias the response still names is left as stored.
func TestWriteProviderAliasesDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := context.Background()
	contentID := fmt.Sprintf("alias-write-%d", time.Now().UnixNano())
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("exec %q: %v", sql, err)
		}
	}
	exec(`INSERT INTO media_items(content_id,type,title) VALUES($1,'movie','Synthetic title')`, contentID)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, contentID)
	})
	// Legacy rows: one the "fr" scope owns (localized in fr), one it does not
	// (localized in de), and another provider's alias.
	exec(`INSERT INTO media_item_aliases(content_id,title,language,kind,provider) VALUES
		($1,'Legacy French','fr','localized','tmdb'),
		($1,'Legacy German','de','localized','tmdb'),
		($1,'Other Provider','','alternate','tvdb')`, contentID)

	list := func() []aliasRow { return listAliasRows(t, pool, contentID) }
	updatedAt := func(title string) time.Time {
		t.Helper()
		var ts time.Time
		if err := pool.QueryRow(ctx, `SELECT updated_at FROM media_item_aliases WHERE content_id = $1 AND title = $2`, contentID, title).Scan(&ts); err != nil {
			t.Fatal(err)
		}
		return ts
	}

	repo := NewItemAliasRepository(pool)
	// A complete fr response; "le film" and "Le Film" share a key, so the later
	// spelling is stored. The unknown kind is stored as alternate.
	if err := repo.RefreshProviderLanguage(ctx, contentID, "TMDB", "fr", []models.MediaItemAlias{
		{Title: "le film", Language: "fr", Kind: "localized"},
		{Title: "Le Film", Language: "fr", Kind: "localized"},
		{Title: "Working Title", Kind: "bogus"},
		{Title: "   "},
	}, true); err != nil {
		t.Fatal(err)
	}
	want := []aliasRow{
		{"Le Film", "fr", "localized", "tmdb", "fr"},
		{"Legacy German", "de", "localized", "tmdb", "<null>"},
		{"Working Title", "", "alternate", "tmdb", "fr"},
		{"Other Provider", "", "alternate", "tvdb", "<null>"},
	}
	if got := list(); !slices.Equal(got, want) {
		t.Fatalf("after complete fr write:\n got %v\nwant %v", got, want)
	}

	// Writing the same response again leaves the stored rows untouched.
	before := updatedAt("Le Film")
	if err := repo.RefreshProviderLanguage(ctx, contentID, "tmdb", "fr", []models.MediaItemAlias{
		{Title: "Le Film", Language: "fr", Kind: "localized"},
		{Title: "Working Title", Kind: "alternate"},
	}, true); err != nil {
		t.Fatal(err)
	}
	if after := updatedAt("Le Film"); !after.Equal(before) {
		t.Fatalf("unchanged alias was rewritten: updated_at %v -> %v", before, after)
	}

	// A partial response merges: nothing is removed.
	if err := repo.RefreshProviderLanguage(ctx, contentID, "tmdb", "fr", []models.MediaItemAlias{
		{Title: "Another Name", Kind: "alternate"},
	}, false); err != nil {
		t.Fatal(err)
	}
	if got := list(); len(got) != len(want)+1 {
		t.Fatalf("partial write removed rows: %v", got)
	}

	// A complete response for the whole provider replaces every tmdb row,
	// including the legacy one the fr scope left alone.
	if err := repo.ReplaceProvider(ctx, contentID, "tmdb", []models.MediaItemAlias{
		{Title: "Only Name", Kind: "original"},
	}); err != nil {
		t.Fatal(err)
	}
	want = []aliasRow{
		{"Only Name", "", "original", "tmdb", ""},
		{"Other Provider", "", "alternate", "tvdb", "<null>"},
	}
	if got := list(); !slices.Equal(got, want) {
		t.Fatalf("after provider replace:\n got %v\nwant %v", got, want)
	}

	// An empty complete response clears its scope.
	if err := repo.ReplaceProvider(ctx, contentID, "tmdb", nil); err != nil {
		t.Fatal(err)
	}
	want = want[1:]
	if got := list(); !slices.Equal(got, want) {
		t.Fatalf("after empty replace:\n got %v\nwant %v", got, want)
	}
}
