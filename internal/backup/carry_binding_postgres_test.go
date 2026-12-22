package backup

import (
	"context"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
)

// A live API key bound to a profile is carried only where its binding
// survives: into a schema that has the column and a restored profile for it.
// Carried without the binding it would act as the whole account.
func TestCarryDropsAProfileKeyItCannotBindDB(t *testing.T) {
	i := slices.IndexFunc(secretTables, func(s secretTable) bool { return s.name == tableAPIKeys })
	live := `[{"id": 1, "user_id": 1, "label": "account", "key_hash": "a", "key_prefix": "", "scopes": []},
		{"id": 2, "user_id": 1, "label": "kid", "key_hash": "b", "key_prefix": "", "scopes": ["watch:read"], "profile_id": "kid"},
		{"id": 3, "user_id": 1, "label": "gone", "key_hash": "c", "key_prefix": "", "scopes": ["watch:read"], "profile_id": "gone"}]`
	for name, tc := range map[string]struct {
		column string
		want   []string
	}{
		"backup from before keys could be bound": {want: []string{"account"}},
		"backup with the column":                 {column: ", profile_id text", want: []string{"account", "kid"}},
	} {
		t.Run(name, func(t *testing.T) {
			pool, dsn := testDB(t)
			ctx := t.Context()
			conn, err := pgx.Connect(ctx, createDatabase(t, pool, dsn))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
			tx, err := conn.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
			if _, err = tx.Exec(ctx, `
				CREATE TABLE api_keys (id bigint PRIMARY KEY, user_id integer NOT NULL, label text NOT NULL,
					key_hash text NOT NULL, key_prefix text NOT NULL DEFAULT '', scopes text[] NOT NULL DEFAULT '{}'`+tc.column+`);
				CREATE TABLE user_profiles (id text, user_id integer);
				CREATE TEMP TABLE carried_owners (id bigint);
				INSERT INTO user_profiles VALUES ('kid', 1);
				INSERT INTO carried_owners VALUES (1)`); err != nil {
				t.Fatal(err)
			}
			result := CarriedCredentials{Kept: map[string]int{}}
			if err = secretTables[i].carryInto(ctx, tx, live, &result); err != nil {
				t.Fatal(err)
			}
			rows, err := tx.Query(ctx, `SELECT label FROM api_keys ORDER BY id`)
			if err != nil {
				t.Fatal(err)
			}
			got, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) || len(result.Dropped) != 3-len(tc.want) {
				t.Fatalf("carried %v, dropped %v", got, result.Dropped)
			}
		})
	}
}

// Restoring a backup taken before abs_rss_feeds gained collection/series columns
// must succeed both when carrying live rows (dropping collection/series feeds
// whose library_item_id is NULL) and during the empty-live fallback.
func TestCarryRSSFeedsPreExpansionSchemaDB(t *testing.T) {
	i := slices.IndexFunc(secretTables, func(s secretTable) bool { return s.name == "abs_rss_feeds" })
	if i < 0 {
		t.Fatal("abs_rss_feeds missing from secretTables")
	}
	live := `[
		{"id": "book-feed", "user_id": 1, "slug": "book", "library_item_id": "book-1", "entity_type": "libraryItem", "entity_id": "book-1"},
		{"id": "col-feed", "user_id": 1, "slug": "col", "library_item_id": null, "entity_type": "collection", "entity_id": "c1", "collection_user_id": 1, "collection_id": "c1"},
		{"id": "ser-feed", "user_id": 1, "slug": "ser", "library_item_id": null, "entity_type": "series", "entity_id": "s1"}
	]`
	for name, tc := range map[string]struct {
		live        string
		want        []string
		wantDropped int
	}{
		"carry live into pre-expansion schema": {live: live, want: []string{"book-feed"}, wantDropped: 2},
		"empty-live fallback":                  {live: "[]", want: nil, wantDropped: 0},
	} {
		t.Run(name, func(t *testing.T) {
			pool, dsn := testDB(t)
			ctx := t.Context()
			conn, err := pgx.Connect(ctx, createDatabase(t, pool, dsn))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
			tx, err := conn.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
			if _, err = tx.Exec(ctx, `
				CREATE TABLE abs_rss_feeds (
					id text PRIMARY KEY,
					user_id integer NOT NULL,
					slug text NOT NULL,
					library_item_id text NOT NULL,
					profile_id uuid
				);
				CREATE TABLE media_items (content_id text PRIMARY KEY);
				CREATE TABLE user_profiles (id text, user_id integer);
				CREATE TEMP TABLE carried_owners (id bigint);
				INSERT INTO media_items VALUES ('book-1');
				INSERT INTO carried_owners VALUES (1);
				INSERT INTO abs_rss_feeds VALUES ('old-backup-feed', 1, 'old', 'book-1', NULL)`); err != nil {
				t.Fatal(err)
			}
			result := CarriedCredentials{Kept: map[string]int{}}
			if err = secretTables[i].carryInto(ctx, tx, tc.live, &result); err != nil {
				t.Fatalf("carryInto failed on pre-expansion abs_rss_feeds schema: %v", err)
			}
			rows, err := tx.Query(ctx, `SELECT id FROM abs_rss_feeds ORDER BY id`)
			if err != nil {
				t.Fatal(err)
			}
			got, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) || len(result.Dropped) != tc.wantDropped {
				t.Fatalf("carried %v (want %v), dropped %v (want %d)", got, tc.want, result.Dropped, tc.wantDropped)
			}
		})
	}
}
