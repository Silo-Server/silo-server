package audiobooks

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// TestABSAuthorsEnforceAdvisoryAgeLimitDB covers the authors list when the
// unfiltered abs_audiobook_author_counts materialized view is populated: an
// advisory-age limit (especially RequireAdvisoryAge, which hides unadvised
// books) and library restrictions must bypass the view and report only authors
// and book counts for books the profile can see.
func TestABSAuthorsEnforceAdvisoryAgeLimitDB(t *testing.T) {
	f := seedABSItemsFixture(t)
	ctx := t.Context()
	store := f.store
	author2ID := f.authorID + 2
	t.Cleanup(func() {
		_, _ = store.Pool.Exec(context.Background(), `DELETE FROM people WHERE id = $1`, author2ID)
	})
	// f.delta stays unadvised (advisory_age IS NULL) under f.authorID;
	// f.alpha (10) and f.bravo (16) sit under author2ID.
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE media_items SET advisory_age = 10 WHERE content_id = $1`, []any{f.alpha}},
		{`UPDATE media_items SET advisory_age = 16 WHERE content_id = $1`, []any{f.bravo}},
		{`INSERT INTO people (id, name) VALUES ($1, $2)`, []any{author2ID, fmt.Sprintf("Advised Author %d", f.suffix)}},
		{`INSERT INTO item_people (id, content_id, person_id, kind) VALUES ($1, $2, $1, $4), ($1::bigint + 1, $3, $1, $4)`,
			[]any{author2ID, f.alpha, f.bravo, models.PersonKindAuthor}},
	} {
		if _, err := store.Pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatalf("seed advisory authors: %v", err)
		}
	}
	if err := store.RefreshAuthorCounts(ctx, 0); err != nil {
		t.Fatalf("refresh author view: %v", err)
	}

	unadvisedAuthor := strconv.FormatInt(f.authorID, 10)
	advisedAuthor := strconv.FormatInt(author2ID, 10)
	allAuthors := map[string]int{unadvisedAuthor: 1, advisedAuthor: 2}
	strict := catalog.AccessFilter{MaturityLimits: access.MaturityLimits{MaxAdvisoryAge: 12, RequireAdvisoryAge: true}}
	for _, tc := range []struct {
		name   string
		filter catalog.AccessFilter
		want   map[string]int
	}{
		{"unrestricted", catalog.AccessFilter{}, allAuthors},
		{"allowed library", catalog.AccessFilter{AllowedLibraryIDs: []int{f.folderID}}, allAuthors},
		{"require flag without advisory limit", catalog.AccessFilter{MaturityLimits: access.MaturityLimits{RequireAdvisoryAge: true}}, allAuthors},
		{"require advisory age hides unadvised and over-limit", strict, map[string]int{advisedAuthor: 1}},
		{"require advisory age below all books", catalog.AccessFilter{MaturityLimits: access.MaturityLimits{MaxAdvisoryAge: 8, RequireAdvisoryAge: true}}, map[string]int{}},
		{"allowed title restores unadvised author", catalog.AccessFilter{MaturityLimits: access.MaturityLimits{MaxAdvisoryAge: 12, RequireAdvisoryAge: true, AllowedTitleIDs: []string{f.delta}}}, map[string]int{unadvisedAuthor: 1, advisedAuthor: 1}},
		{"lenient advisory limit hides over-limit book", catalog.AccessFilter{MaturityLimits: access.MaturityLimits{MaxAdvisoryAge: 12}}, map[string]int{unadvisedAuthor: 1, advisedAuthor: 1}},
		{"whitespace rating ceiling fails closed", catalog.AccessFilter{MaturityLimits: access.MaturityLimits{MaxContentRating: " "}}, map[string]int{}},
		{"excluded media type", catalog.AccessFilter{ExcludedMediaTypes: []string{"audiobook"}}, map[string]int{}},
		{"disallowed library", catalog.AccessFilter{AllowedLibraryIDs: []int{-1}}, map[string]int{}},
		{"empty allowed library list", catalog.AccessFilter{AllowedLibraryIDs: []int{}}, map[string]int{}},
		{"disabled requested library", catalog.AccessFilter{DisabledLibraryIDs: []int{f.folderID}}, map[string]int{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authors, total, err := store.ListLibraryAuthors(ctx, int64(f.folderID), 0, 0, "name", false, tc.filter)
			if err != nil {
				t.Fatalf("ListLibraryAuthors: %v", err)
			}
			got := make(map[string]int, len(authors))
			for _, a := range authors {
				got[a.ID] = a.NumBooks
			}
			if total != len(tc.want) || !maps.Equal(got, tc.want) {
				t.Errorf("ListLibraryAuthors = %v (total %d), want %v (total %d)", got, total, tc.want, len(tc.want))
			}
		})
	}

	// Cross-check ListAudiobooks under the strict advisory limit: only f.alpha
	// is visible, matching the single book counted under advisedAuthor above.
	items, itemTotal, err := store.ListAudiobooks(ctx, int64(f.folderID), 0, 0, strict, abs.ItemsQuery{})
	if err != nil || itemTotal != 1 || !slices.Equal(contentIDsOf(items), []string{f.alpha}) {
		t.Errorf("ListAudiobooks(strict advisory) = %v (total %d, err %v), want [%s]", contentIDsOf(items), itemTotal, err, f.alpha)
	}
}
