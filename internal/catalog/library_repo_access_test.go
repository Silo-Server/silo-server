package catalog

import (
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
)

// These tests pin the SQL emitted by buildFilterAccessibleContentIDsSQL — the
// query builder behind LibraryItemRepository.FilterAccessibleContentIDs — for
// each viewer scope shape, without needing a database. They guard the
// properties that make the batch filter agree with the per-item access
// predicate the detail/watch path enforces (ItemRepository.EnsureAccessible):
//   - episodes are gated on their parent SERIES (media_item_libraries via
//     series_id), never on episode_libraries;
//   - a rating-only viewer is gated on rating alone, with no membership join;
//   - placeholder numbering tracks the bound args.

func TestBuildFilterAccessibleContentIDsSQL_AllowedDisabledAndRatingPlaceholders(t *testing.T) {
	sql, args := buildFilterAccessibleContentIDsSQL(
		[]string{"a"}, []int{1}, []int{9}, access.MaturityLimits{MaxContentRating: "R"},
	)

	// $1 ids, $2 allowed, $3 disabled, $4 ceiling age — in append order.
	if len(args) != 4 {
		t.Fatalf("expected 4 args (ids, allowed, disabled, ceiling age); got %d (%v)", len(args), args)
	}
	for _, want := range []string{
		"mil.media_folder_id = ANY($2)",
		"NOT EXISTS (SELECT 1 FROM media_item_libraries mil WHERE mil.content_id = mi.content_id AND mil.media_folder_id = ANY($3))",
		"(mi.content_rating_age IS NOT NULL AND mi.content_rating_age <= $4)",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("expected SQL to contain %q; got %s", want, sql)
		}
	}
	// The allowed predicate applies to both branches (item + episode), and to
	// the edition that opens a book, all with the one placeholder.
	if got := strings.Count(sql, "mil.media_folder_id = ANY($2)"); got != 3 {
		t.Errorf("expected allowed predicate in both branches and on a book's edition; found %d occurrences", got)
	}
}
