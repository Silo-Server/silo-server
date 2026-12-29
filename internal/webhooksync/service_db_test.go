package webhooksync

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/historyimport"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// failingWatchStores fails the next write of one kind, "history" or
// "progress", of any user store while fail names it, after which it clears.
type failingWatchStores struct {
	userstore.UserStoreProvider
	fail *string
}

func (p failingWatchStores) ForUser(ctx context.Context, userID int) (userstore.UserStore, error) {
	store, err := p.UserStoreProvider.ForUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	return failingWatchStore{UserStore: store, fail: p.fail}, nil
}

type failingWatchStore struct {
	userstore.UserStore
	fail *string
}

func (s failingWatchStore) failing(kind string) bool {
	if *s.fail != kind {
		return false
	}
	*s.fail = ""
	return true
}

func (s failingWatchStore) AddHistoryIfMissing(ctx context.Context, entry userstore.WatchHistoryEntry) (bool, error) {
	if s.failing("history") {
		return false, errors.New("synthetic history insert failure")
	}
	return s.UserStore.AddHistoryIfMissing(ctx, entry)
}

func (s failingWatchStore) SetProgressAt(ctx context.Context, profileID, mediaItemID string, position, duration float64, completed bool, updatedAt time.Time) error {
	if s.failing("progress") {
		return errors.New("synthetic progress write failure")
	}
	return s.UserStore.SetProgressAt(ctx, profileID, mediaItemID, position, duration, completed, updatedAt)
}

// A completion whose history or progress write fails is applied when the
// provider redelivers it: it reaches watch history once and the item is
// played (#5525; the progress case from the #5622 review).
func TestRedeliveredCompletionAfterFailedHistoryWriteDB(t *testing.T) {
	for _, write := range []string{"history", "progress"} {
		t.Run(write, func(t *testing.T) { testRedeliveredCompletionAfterFailedWrite(t, write) })
	}
}

func testRedeliveredCompletionAfterFailedWrite(t *testing.T, write string) {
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
	cipher, err := secret.New([]byte("synthetic-webhook-sync-test-key-material"))
	if err != nil {
		t.Fatal(err)
	}
	fail := ""
	stores := failingWatchStores{UserStoreProvider: pgstore.NewPostgresProvider(pool), fail: &fail}
	svc := NewService(NewRepository(pool, cipher), historyimport.NewRepository(pool, cipher), stores)

	suffix := uuid.NewString()
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, "webhook-sync-"+suffix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	mediaItemID, tmdbID, profileID := "webhook-sync-movie-"+suffix, "webhook-sync-"+suffix, uuid.NewString()
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, mediaItemID)
	})
	folder := seedWebhookLibrary(t, pool, suffix)
	connectionID := uuid.NewString()
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO user_profiles(id,user_id,name) VALUES($1,$2,'Viewer')`, []any{profileID, userID}},
		{`INSERT INTO media_items(content_id,type,title,status,tmdb_id) VALUES($1,'movie','Movie','matched',$2)`, []any{mediaItemID, tmdbID}},
		{`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES ($1,$2)`, []any{mediaItemID, folder}},
		{`INSERT INTO webhook_sync_connections(id,user_id,provider,webhook_secret) VALUES($1,$2,$3,$4)`, []any{connectionID, userID, ProviderJellyfin, suffix}},
		{`INSERT INTO webhook_sync_profile_mappings(connection_id,external_user_id,external_user_name,silo_profile_id) VALUES($1,'external-user','Viewer',$2)`, []any{connectionID, profileID}},
	} {
		if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatalf("%s: %v", stmt.sql, err)
		}
	}
	item := fmt.Sprintf(`"user": { "id": "external-user", "name": "Viewer" },
		"item": { "id": "external-item", "type": "Movie", "name": "Movie", "provider_ids": { "tmdb": %q } }`, tmdbID)
	deliver := func(body string) *ProcessWebhookResult {
		t.Helper()
		req := httptest.NewRequest("POST", "/webhook", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		result, _ := svc.ProcessWebhookBounded(ctx, suffix, req, 1<<20)
		if result == nil {
			t.Fatal("no result")
		}
		return result
	}
	start := time.Date(2026, 4, 7, 12, 0, 0, 0, time.UTC)
	stop := fmt.Sprintf(`{ "notification_type": "PlaybackStop", "timestamp": %q, %s,
		"playback": { "position_ticks": 1200000000, "played_to_completion": false, "runtime_ticks": 6000000000 } }`,
		start.Format(time.RFC3339Nano), item)
	played := fmt.Sprintf(`{ "notification_type": "UserDataSaved", "timestamp": %q, %s,
		"user_data": { "save_reason": "TogglePlayed", "played": true } }`, start.Add(time.Hour).Format(time.RFC3339Nano), item)

	if result := deliver(stop); result.Outcome != OutcomeApplied {
		t.Fatalf("partial stop: outcome %q (%s), want applied", result.Outcome, result.Summary)
	}
	fail = write
	if result := deliver(played); result.Outcome == OutcomeApplied {
		t.Fatalf("completion with a failing %s write: outcome %q, want it to fail", write, result.Outcome)
	}
	if result := deliver(played); result.Outcome != OutcomeApplied {
		t.Fatalf("redelivered completion: outcome %q (%s), want applied", result.Outcome, result.Summary)
	}

	store, err := stores.ForUser(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	if progress, err := store.GetProgress(ctx, profileID, mediaItemID); err != nil || progress == nil || !progress.Completed {
		t.Errorf("progress after the redelivery: %+v, err %v; want completed", progress, err)
	}
	history, err := store.ListCompletedHistoryItems(ctx, userstore.CompletedHistoryItemQuery{ProfileID: profileID, MediaItemIDs: []string{mediaItemID}})
	// Rows are grouped per item, so one play is a PlayCount of 1.
	if err != nil || len(history) != 1 || history[0].PlayCount != 1 {
		t.Errorf("completed history after the redelivery: %+v, err %v; want one play", history, err)
	}
}

// A few seconds of playback on the other server, or a stop at its very start,
// leaves the profile's resume point and watch history alone.
func TestShortWebhookStopKeepsResumePointDB(t *testing.T) {
	f := newOrderFixture(t, 1)
	svc := f.node(t, f.pool, nil)
	at := time.Date(2026, 4, 7, 12, 0, 0, 0, time.UTC)
	for i, stop := range []struct {
		seconds int
		want    string
	}{
		{3600, OutcomeApplied},
		{5, OutcomeSkipped},
		{0, OutcomeSkipped},
	} {
		result, err := f.deliver(t.Context(), svc, f.stop(0, at.Add(time.Duration(i)*time.Hour), stop.seconds))
		if err != nil {
			t.Fatal(err)
		}
		if result.Outcome != stop.want {
			t.Errorf("stop at %d seconds: outcome %q (%s), want %q", stop.seconds, result.Outcome, result.Summary, stop.want)
		}
		f.requireState(t, 0, "3600", at)
	}
	var plays int
	if err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM user_watch_history WHERE user_id = $1 AND media_item_id = $2`, f.userID, f.item(0)).Scan(&plays); err != nil {
		t.Fatal(err)
	}
	if plays != 1 {
		t.Errorf("watch history has %d plays, want only the stop at 3600 seconds", plays)
	}
}
