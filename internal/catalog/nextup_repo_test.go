package catalog

import (
	"strings"
	"testing"
)

func TestBuildListNextUpQuery_DroppedSeriesExcludedFromEveryWalkStep(t *testing.T) {
	t.Parallel()

	dropped := []string{"series-dropped"}
	query, args := buildListNextUpQuery(NextUpQuery{
		UserID:           7,
		ProfileID:        "profile-1",
		droppedSeriesIDs: dropped,
	}, 20, &nextUpWalkCursor{mediaItemID: "m", seen: []string{"s"}})
	if got := strings.Count(query, "AND NOT (e.series_id = ANY($7::text[]))"); got != 2 {
		t.Fatalf("expected dropped exclusion in seed and recursive step, got %d:\n%s", got, query)
	}
	if len(args) != 7 {
		t.Fatalf("expected dropped IDs as the seventh arg, got %v", args)
	}

	withoutDrops, _ := buildListNextUpQuery(NextUpQuery{UserID: 7, ProfileID: "profile-1"}, 20, nil)
	if strings.Contains(withoutDrops, "::text[]))") {
		t.Fatalf("query without drops must not carry the exclusion:\n%s", withoutDrops)
	}

	scoped, _ := buildListNextUpQuery(NextUpQuery{UserID: 7, ProfileID: "profile-1", SeriesID: "series-dropped", droppedSeriesIDs: dropped}, 20, nil)
	if strings.Contains(scoped, "ANY($") {
		t.Fatalf("series-scoped query must not exclude drops:\n%s", scoped)
	}

	resumable, resumableArgs := buildListResumableFirstEpisodesQuery(NextUpQuery{UserID: 7, ProfileID: "profile-1", droppedSeriesIDs: dropped}, []string{"ep"})
	if !strings.Contains(resumable, "AND NOT (e.series_id = ANY($4::text[]))") || len(resumableArgs) != 4 {
		t.Fatalf("global resumable query must exclude drops, got args %v:\n%s", resumableArgs, resumable)
	}
}
