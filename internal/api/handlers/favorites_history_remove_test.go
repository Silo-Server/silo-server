package handlers

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

type fakeHistoryItemRepo struct {
	items        map[string]*models.MediaItem
	inaccessible map[string]bool
}

func (r *fakeHistoryItemRepo) GetByID(_ context.Context, contentID string) (*models.MediaItem, error) {
	item, ok := r.items[contentID]
	if !ok {
		return nil, catalog.ErrItemNotFound
	}
	return item, nil
}

func (r *fakeHistoryItemRepo) GetByIDs(_ context.Context, contentIDs []string) ([]*models.MediaItem, error) {
	result := make([]*models.MediaItem, 0, len(contentIDs))
	for _, contentID := range contentIDs {
		if item, ok := r.items[contentID]; ok {
			result = append(result, item)
		}
	}
	return result, nil
}

func (r *fakeHistoryItemRepo) ListSeriesIDs(_ context.Context, ids []string) ([]string, error) {
	var out []string
	for _, id := range ids {
		if item, ok := r.items[id]; ok && item.Type == "series" {
			out = append(out, id)
		}
	}
	return out, nil
}

func (r *fakeHistoryItemRepo) EnsureAccessible(_ context.Context, contentID string, _ catalog.AccessFilter) error {
	if r.inaccessible[contentID] {
		return catalog.ErrItemNotFound
	}
	return nil
}

func (r *fakeHistoryItemRepo) EnsureAccessibleIDs(ctx context.Context, ids []string, filter catalog.AccessFilter) (map[string]bool, error) {
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = r.EnsureAccessible(ctx, id, filter) == nil
	}
	return out, nil
}

// An imported watch can match an episode the catalog knows from metadata but
// that has no file in any library. The history page still shows it on its
// series card, so removing the show, a season, or the episode by show scope
// must hide it too, or the series card can never be cleared. File-less
// episodes nobody watched stay out of the removal.
func TestRemoveHistoryHidesEpisodesWithoutLibraryFilePostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}

	prefix := fmt.Sprintf("history-remove-%d", time.Now().UnixNano())
	series := prefix + "-series"
	season := prefix + "-season-1"
	onDisk, providerOnly, neverWatched := prefix+"-s01e01", prefix+"-s01e02", prefix+"-s01e03"
	partyOnly := prefix + "-s01e04"
	var folder, userID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type,name,enabled) VALUES ('series',$1,true) RETURNING id`, prefix).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username,role) VALUES ($1,'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, userID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id=$1`, series)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id=$1`, folder)
	})
	exec(`INSERT INTO media_items (content_id,type,title) VALUES ($1,'series','History Series')`, series)
	exec(`INSERT INTO media_item_libraries (content_id,media_folder_id) VALUES ($1,$2)`, series, folder)
	if err := catalog.NewSeasonRepository(pool).Upsert(ctx, &models.Season{ContentID: season, SeriesID: series, SeasonNumber: 1, Title: "Season 1", DefaultMetadataLanguage: "en"}); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO episodes (content_id,series_id,season_id,season_number,episode_number,title) VALUES ($1,$3,$4,1,1,'On disk'), ($2,$3,$4,1,2,'Provider only'), ($5,$3,$4,1,3,'Never watched'), ($6,$3,$4,1,4,'Shared bookmark only')`,
		onDisk, providerOnly, series, season, neverWatched, partyOnly)
	exec(`INSERT INTO episode_libraries (episode_id,media_folder_id) VALUES ($1,$2)`, onDisk, folder)
	profileID := fmt.Sprintf("00000000-0000-4000-8000-%012d", time.Now().UnixNano()%1_000_000_000_000)
	exec(`INSERT INTO user_profiles (id,user_id,name) VALUES ($1,$2,'History fixture')`, profileID, userID)

	store, err := pgstore.NewPostgresProvider(pool).ForUser(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	episodes := catalog.NewEpisodeRepository(pool)
	handler := NewPersonalDataHandler(testUserStoreProvider{store: store}, &fakeHistoryItemRepo{
		items: map[string]*models.MediaItem{series: {ContentID: series, Type: "series", Title: "History Series"}},
	})
	handler.SetEpisodeRepo(episodes)
	handler.SetSeasonRepo(catalog.NewSeasonRepository(pool))

	// Removal hides every watch up to the removal time, so each round records
	// its watches after it.
	watchedAt := time.Now().UTC().Add(time.Hour)
	for _, target := range []HistoryRemovalTarget{
		{ContentID: series, Scope: historyRemovalScopeShow},
		{ContentID: season, Scope: historyRemovalScopeShow},
		{ContentID: season, Scope: historyRemovalScopeItem},
		{ContentID: onDisk, Scope: historyRemovalScopeShow},
	} {
		watchedAt = watchedAt.Add(24 * time.Hour)
		for _, id := range []string{onDisk, providerOnly} {
			if err := store.AddHistory(ctx, userstore.WatchHistoryEntry{ProfileID: profileID, MediaItemID: id, WatchedAt: watchedAt.Format(time.RFC3339), Completed: true, Source: userstore.WatchHistorySourceImport}); err != nil {
				t.Fatal(err)
			}
		}
		entries, err := store.ListHistory(ctx, profileID, 10, 0)
		if err != nil {
			t.Fatal(err)
		}
		display, err := catalog.ResolveHistoryDisplayRows(ctx, entries, episodes)
		if err != nil {
			t.Fatal(err)
		}
		if len(display) != 2 || display[0].DisplayID != series || display[1].DisplayID != series {
			t.Fatalf("%+v: history display = %+v, want both watches on the series card", target, display)
		}

		// This profile has a party bookmark even though its personal history
		// and progress contain no entry for the missing episode.
		exec(`INSERT INTO watch_together_history(user_id,profile_id,unit_id,group_key,content_id,file_id,duration_seconds,position_seconds,completed,updated_at)
			VALUES($1,$2,$3,'roster',$4,42,120,30,false,now()-interval '1 minute')`, userID, profileID, series, partyOnly)
		if err := handler.RemoveHistory(ctx, userID, profileID, catalog.AccessFilter{}, []HistoryRemovalTarget{target}); err != nil {
			t.Fatalf("%+v: RemoveHistory: %v", target, err)
		}
		var retained bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM watch_together_history WHERE user_id=$1 AND profile_id=$2 AND content_id=$3)`, userID, profileID, partyOnly).Scan(&retained); err != nil || retained {
			t.Fatalf("%+v: party bookmark survived removal: retained=%t err=%v", target, retained, err)
		}
		entries, err = store.ListHistory(ctx, profileID, 10, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("%+v: history after removal = %+v, want every episode of the series card hidden", target, entries)
		}
	}
	var hiddenUnwatched int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM user_history_hidden_items WHERE user_id=$1 AND media_item_id IN ($2,$3)`, userID, neverWatched, partyOnly).Scan(&hiddenUnwatched); err != nil {
		t.Fatal(err)
	}
	if hiddenUnwatched != 0 {
		t.Fatalf("removal hid the unwatched file-less episode; want it left out")
	}
}

// A partial stop and a mark-played in one second: the completed play is the
// card's watch even when the raw page lists the partial row first, and the
// card stays on the page.
func TestHistoryPageCardsShowTheCompletedPlayOfASecond(t *testing.T) {
	ctx := t.Context()
	store := newHouseholdTestStore(t)
	if err := store.CreateProfile(ctx, userstore.Profile{ID: "p1", Name: "p1"}); err != nil {
		t.Fatal(err)
	}
	for _, e := range []userstore.WatchHistoryEntry{
		{ID: "a-completed", Completed: true},
		{ID: "z-partial"},
	} {
		e.ProfileID, e.MediaItemID, e.WatchedAt = "p1", "movie", "2026-01-05T00:00:00Z"
		if err := store.AddHistory(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	handler := NewPersonalDataHandler(testUserStoreProvider{store: store}, &fakeHistoryItemRepo{
		items: map[string]*models.MediaItem{"movie": {ContentID: "movie", Type: "movie", Title: "Movie"}},
	})
	entries, err := handler.HistoryPage(ctx, 1, "p1", nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].ID != "z-partial" {
		t.Fatalf("raw page = %+v, want the partial row first", entries)
	}
	cards, err := handler.HistoryPageCards(ctx, SectionViewer{Access: catalog.AccessFilter{UserID: 1, ProfileID: "p1"}}, entries)
	if err != nil {
		t.Fatal(err)
	}
	if len(cards) != 1 || cards[0].Entry.ID != "a-completed" {
		t.Fatalf("cards = %+v, want one card with the completed play", cards)
	}
}
