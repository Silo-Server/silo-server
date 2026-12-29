package usercollections

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// staticOwners answers one filter for every owner, or fails.
type staticOwners struct {
	filter catalog.AccessFilter
	err    error
	asked  []string
}

func (o *staticOwners) OwnerFilter(_ context.Context, _ int, owner string) (catalog.AccessFilter, error) {
	o.asked = append(o.asked, owner)
	return o.filter, o.err
}

type countingTMDBListFetcher struct{ calls int }

func (f *countingTMDBListFetcher) GetList(context.Context, int, int) ([]catalog.TMDBCollectionEntry, error) {
	f.calls++
	return nil, nil
}

func TestRunSyncFailsVisiblyWhenOwnerAccessIsUnavailable(t *testing.T) {
	next := time.Date(2026, 10, 4, 6, 0, 0, 0, time.UTC)
	importOf := func(creator string) *userstore.Collection {
		return &userstore.Collection{
			ID:               "c",
			CreatorProfileID: creator,
			SourceConfig:     `{"mode":"tmdb_list","url":"https://www.themoviedb.org/list/310"}`,
			ItemCount:        12,
			NextSyncAt:       &next,
		}
	}
	cases := []struct {
		name       string
		owners     catalog.PersonalCollectionAccess
		collection *userstore.Collection
	}{
		{"the owner's access cannot be resolved", &staticOwners{err: errors.New("policy evaluation failed")}, importOf("owner")},
		{"owner access is not wired", nil, importOf("owner")},
		{"the collection has no owner", &staticOwners{}, importOf("")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fetcher := &countingTMDBListFetcher{}
			svc := NewService(nil, nil, nil, tc.owners, nil, slog.New(slog.DiscardHandler))
			svc.TMDBLists = fetcher
			store := &mockSyncUserStore{}

			result, updated, err := svc.RunSync(t.Context(), 7, store, tc.collection)
			if !errors.Is(err, ErrOwnerAccessUnavailable) {
				t.Fatalf("RunSync error = %v, want ErrOwnerAccessUnavailable", err)
			}
			if result != nil || updated != nil {
				t.Fatalf("RunSync returned a result %+v / %+v for a failed sync", result, updated)
			}
			if fetcher.calls != 0 {
				t.Fatalf("fetched the source %d times without the owner's access", fetcher.calls)
			}
			if store.replacedItems != nil {
				t.Fatalf("replaced the members with %v without the owner's access", store.replacedItems)
			}
			// The failure is recorded on the collection, so the owner sees it
			// whether the sync ran on a schedule or by hand, and the members
			// and next run are left as they were.
			state := store.syncState
			if state.ID != "c" || state.Status != "failed" || state.Message != ErrOwnerAccessUnavailable.Error() {
				t.Fatalf("sync state = %+v, want a failed status with the owner access message", state)
			}
			if state.ItemCount != 12 || state.NextSyncAt == nil || !state.NextSyncAt.Equal(next) || state.LastSyncAt.IsZero() {
				t.Fatalf("sync state = %+v, want item count 12, the same next sync and a sync time", state)
			}
		})
	}
}

func TestSyncSkipsRemovedTitlesBeforeLimitDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	removed, listed := uuid.NewString(), uuid.NewString()
	ids := []string{removed, listed}
	var folder int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name) VALUES ('movies',$1) RETURNING id`, listed).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id=ANY($1)`, ids)
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id=$1`, folder)
	}()
	if _, err := pool.Exec(ctx, `INSERT INTO media_items(content_id,type,title) SELECT id,'movie',id FROM unnest($1::text[]) id`, ids); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES ($1,$2)`, listed, folder); err != nil {
		t.Fatal(err)
	}
	svc := Service{items: catalog.NewItemRepository(pool)}
	members, _, unmatched, err := svc.selectMembers(ctx, catalog.AccessFilter{}, SourceConfig{Limit: new(1)}, ids)
	if err != nil {
		t.Fatal(err)
	}
	if len(members) != 1 || members[0].MediaItemID != listed || unmatched != 1 {
		t.Fatalf("got %v and %d unmatched, want only the listed title and one unmatched", members, unmatched)
	}
}
