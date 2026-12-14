package catalog

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// TestReplaceByContentIDWritesOnlyTheDifferenceDB pins the set-based replace
// of an item's durable provider IDs: it adds and removes only what changed,
// leaves an unchanged row unwritten (its created_at and row version stay),
// never touches a provider Replace does not manage (manga_series), and an ID
// another item holds fails the whole replace.
func TestReplaceByContentIDWritesOnlyTheDifferenceDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := context.Background()
	stamp := time.Now().UnixNano()
	series := fmt.Sprintf("replace-provider-ids-series-%d", stamp)
	other := fmt.Sprintf("replace-provider-ids-other-%d", stamp)
	id := func(prefix string) string { return fmt.Sprintf("%s%d", prefix, stamp) }
	t.Cleanup(func() {
		batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{series, other})
	})
	batchEquivExec(t, pool, `
		INSERT INTO media_items (content_id, type, title, genres)
		VALUES ($1, 'series', 'Replace Provider IDs', '{}'::text[]),
			($2, 'series', 'Holds An ID', '{}'::text[])`, series, other)
	batchEquivExec(t, pool, `
		INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id)
		VALUES ($1, 'series', 'manga_series', $2), ($3, 'series', 'tvdb', $4)`,
		series, id("anchor-"), other, id("held-"))
	repo := NewProviderIDRepository(pool)
	replace := func(ids map[string]string) {
		t.Helper()
		if err := repo.ReplaceByContentID(ctx, series, ids); err != nil {
			t.Fatalf("ReplaceByContentID(%v): %v", ids, err)
		}
	}
	type rowState struct{ createdAt, updatedAt time.Time }
	rowStates := func() map[string]rowState {
		t.Helper()
		rows, err := pool.Query(ctx, `
			SELECT provider, created_at, updated_at FROM media_item_provider_ids WHERE content_id = $1`, series)
		if err != nil {
			t.Fatalf("read provider id rows: %v", err)
		}
		defer rows.Close()
		out := map[string]rowState{}
		for rows.Next() {
			var provider string
			var state rowState
			if err := rows.Scan(&provider, &state.createdAt, &state.updatedAt); err != nil {
				t.Fatalf("scan provider id row: %v", err)
			}
			out[provider] = state
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("iterate provider id rows: %v", err)
		}
		return out
	}
	past := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	agePastRows := func() {
		t.Helper()
		batchEquivExec(t, pool, `
			UPDATE media_item_provider_ids SET created_at = $2, updated_at = $2 WHERE content_id = $1`, series, past)
	}

	// Into an item with only its anchor: the managed IDs are added and the
	// query-only key is not stored.
	replace(map[string]string{"tmdb": id("1"), "imdb": id("tt"), "_filepath": "/shows/a"})
	assertDurableProviderIDs(t, pool, series, map[string]string{
		"manga_series": id("anchor-"), "tmdb": id("1"), "imdb": id("tt"),
	})

	// A partial change: the unchanged tmdb row is not written, imdb is
	// removed, tvdb is added, and the anchor stays.
	agePastRows()
	replace(map[string]string{"tmdb": id("1"), "tvdb": id("2")})
	assertDurableProviderIDs(t, pool, series, map[string]string{
		"manga_series": id("anchor-"), "tmdb": id("1"), "tvdb": id("2"),
	})
	states := rowStates()
	if got := states["tmdb"]; !got.createdAt.Equal(past) || !got.updatedAt.Equal(past) {
		t.Fatalf("unchanged tmdb row was rewritten: %+v, want created_at and updated_at %v", got, past)
	}
	if got := states["manga_series"]; !got.updatedAt.Equal(past) {
		t.Fatalf("anchor row was rewritten: %+v", got)
	}
	if got := states["tvdb"]; got.createdAt.Equal(past) {
		t.Fatalf("new tvdb row carries the old created_at: %+v", got)
	}

	// A changed value updates its row in place: created_at stays.
	agePastRows()
	replace(map[string]string{"tmdb": id("3"), "tvdb": id("2")})
	assertDurableProviderIDs(t, pool, series, map[string]string{
		"manga_series": id("anchor-"), "tmdb": id("3"), "tvdb": id("2"),
	})
	states = rowStates()
	if got := states["tmdb"]; !got.createdAt.Equal(past) || got.updatedAt.Equal(past) {
		t.Fatalf("changed tmdb row = %+v, want created_at %v kept and updated_at advanced", got, past)
	}
	if got := states["tvdb"]; !got.updatedAt.Equal(past) {
		t.Fatalf("unchanged tvdb row was rewritten: %+v", got)
	}

	// An ID another item of the type holds fails the replace, which leaves
	// every row as it was.
	if err := repo.ReplaceByContentID(ctx, series, map[string]string{"tvdb": id("held-")}); err == nil {
		t.Fatal("ReplaceByContentID with another item's tvdb id succeeded, want a unique-key error")
	}
	assertDurableProviderIDs(t, pool, series, map[string]string{
		"manga_series": id("anchor-"), "tmdb": id("3"), "tvdb": id("2"),
	})

	// An empty replace removes every managed row and keeps the anchor.
	replace(nil)
	assertDurableProviderIDs(t, pool, series, map[string]string{"manga_series": id("anchor-")})
	assertDurableProviderIDs(t, pool, other, map[string]string{"tvdb": id("held-")})
}
