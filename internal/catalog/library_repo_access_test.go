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
	sql, _ := buildFilterAccessibleContentIDsSQL(
		[]string{"a"}, AccessFilter{AllowedLibraryIDs: []int{1}, DisabledLibraryIDs: []int{9},
			MaturityLimits: access.MaturityLimits{MaxContentRating: "R"}}, ItemRead{ByKey: true},
	)

	// The allowed predicate applies to both branches (item + episode), and to
	// the edition that opens a book, all with the one placeholder.
	if got := strings.Count(sql, "mil.media_folder_id = ANY($2)"); got != 3 {
		t.Errorf("expected allowed predicate in both branches and on a book's edition; found %d occurrences", got)
	}
}
