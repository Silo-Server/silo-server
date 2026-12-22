package catalog

import (
	"strings"
	"testing"
)

func TestParseDurationRejectsMalformedInput(t *testing.T) {
	if _, err := parseDuration("1'; SELECT 1; --d"); err == nil {
		t.Fatal("expected malformed duration to be rejected")
	}
	if got, err := parseDuration("2Y"); err != nil || got != "2 years" {
		t.Fatalf("parseDuration(2Y) = %q, %v; want 2 years", got, err)
	}
}

// TestMovieScopeSkipsSeriesPlayRollups checks that a movie library, which holds
// no series, does not pay for looking its viewer's plays up in episodes. The
// results are the same either way, so only the SQL shows it.
func TestMovieScopeSkipsSeriesPlayRollups(t *testing.T) {
	for scope, wantEpisodes := range map[string]bool{"movie": false, "series": true, "": true} {
		qb := NewQueryBuilder("mi").WithUserScope(1, "profile-1").WithMediaScope(scope)
		inProgress, _, err := qb.Build(QueryDefinition{Groups: []QueryGroup{{Match: "all", Rules: []QueryRule{{Field: "in_progress", Op: "is", Value: true}}}}})
		if err != nil {
			t.Fatal(err)
		}
		plays, err := qb.BuildSortPlan(QuerySort{Field: "plays", Order: "desc"})
		if err != nil {
			t.Fatal(err)
		}
		progress, err := qb.BuildSortPlan(QuerySort{Field: "progress", Order: "desc"})
		if err != nil {
			t.Fatal(err)
		}
		for what, sql := range map[string]string{
			"in_progress rule": inProgress,
			"plays sort":       strings.Join(plays.Joins, "\n"),
			"progress sort":    strings.Join(progress.Joins, "\n"),
		} {
			if got := strings.Contains(sql, " episodes "); got != wantEpisodes {
				t.Errorf("scope %q: %s reads episodes = %v, want %v\n%s", scope, what, got, wantEpisodes, sql)
			}
		}
	}
}
