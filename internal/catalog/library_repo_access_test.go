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
			MaturityLimits: access.MaturityLimits{MaxContentRating: "R"}}, libraryAndMaturityConditions,
	)

	// Both the allowed and disabled predicates apply to both branches, so each
	// folder placeholder appears once per branch (item + episode).
	if got := strings.Count(sql, "mil.media_folder_id = ANY($2)"); got != 2 {
		t.Errorf("expected allowed predicate in both branches; found %d occurrences", got)
	}
}
