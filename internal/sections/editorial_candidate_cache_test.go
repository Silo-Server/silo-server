package sections

import (
	"context"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
)

func TestCachedEditorialCandidatesSeparatesAccessScopeAndExpires(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 5, 2, 12, 0, 0, 0, time.UTC)
	f := &Fetcher{
		Clock: fixedClock(now),
	}
	calls := 0
	loader := func(context.Context, string, *int, []int, catalog.AccessFilter) ([]string, error) {
		calls++
		return []string{time.Unix(int64(calls), 0).UTC().Format(time.RFC3339)}, nil
	}

	filter := catalog.AccessFilter{MaturityLimits: access.MaturityLimits{MaxContentRating: "PG-13"}}
	if _, err := f.cachedEditorialCandidates(context.Background(), "actor", nil, nil, filter, time.Hour, loader); err != nil {
		t.Fatalf("first cachedEditorialCandidates: %v", err)
	}
	if _, err := f.cachedEditorialCandidates(context.Background(), "actor", nil, nil, catalog.AccessFilter{
		MaturityLimits: access.MaturityLimits{MaxContentRating: "R"},
	}, time.Hour, loader); err != nil {
		t.Fatalf("different filter cachedEditorialCandidates: %v", err)
	}

	f.Clock = fixedClock(now.Add(2 * time.Hour))
	if _, err := f.cachedEditorialCandidates(context.Background(), "actor", nil, nil, filter, time.Hour, loader); err != nil {
		t.Fatalf("expired cachedEditorialCandidates: %v", err)
	}

	if calls != 3 {
		t.Fatalf("loader calls = %d, want 3", calls)
	}
}

func TestCachedEditorialCandidatesSeparatesNilAndEmptyLibraryScope(t *testing.T) {
	t.Parallel()

	f := &Fetcher{
		Clock: fixedClock(time.Date(2026, 5, 2, 12, 0, 0, 0, time.UTC)),
	}
	calls := 0
	loader := func(context.Context, string, *int, []int, catalog.AccessFilter) ([]string, error) {
		calls++
		return []string{"ok"}, nil
	}

	if _, err := f.cachedEditorialCandidates(context.Background(), "actor", nil, nil, catalog.AccessFilter{}, time.Hour, loader); err != nil {
		t.Fatalf("nil scope cachedEditorialCandidates: %v", err)
	}
	if _, err := f.cachedEditorialCandidates(context.Background(), "actor", nil, []int{}, catalog.AccessFilter{}, time.Hour, loader); err != nil {
		t.Fatalf("empty scope cachedEditorialCandidates: %v", err)
	}

	if calls != 2 {
		t.Fatalf("loader calls = %d, want 2", calls)
	}
}
