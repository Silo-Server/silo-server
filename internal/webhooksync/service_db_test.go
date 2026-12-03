package webhooksync

import (
	"bytes"
	"context"
	"encoding/json"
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

// An item marked unplayed and then played again within one second ends up
// watched on the mapped profile. The removal watermark is microsecond-precise,
// so the played mark must be compared and stored at that precision too.
func TestProcessWebhookPlayedInSameSecondAsUnplayedDB(t *testing.T) {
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
	stores := pgstore.NewPostgresProvider(pool)
	svc := NewService(NewRepository(pool, cipher), historyimport.NewRepository(pool, cipher), stores)

	for _, tc := range []struct {
		provider string
		payload  func(played bool, at time.Time, tmdbID string) string
	}{
		{ProviderJellyfin, func(played bool, at time.Time, tmdbID string) string {
			return fmt.Sprintf(`{
				"notification_type": "UserDataSaved",
				"timestamp": %q,
				"user": { "id": "external-user", "name": "Viewer" },
				"item": { "id": "external-item", "type": "Movie", "name": "Movie", "provider_ids": { "tmdb": %q } },
				"user_data": { "save_reason": "TogglePlayed", "played": %t }
			}`, at.Format(time.RFC3339Nano), tmdbID, played)
		}},
		{ProviderEmby, func(played bool, at time.Time, tmdbID string) string {
			event := "item.markunplayed"
			if played {
				event = "item.markplayed"
			}
			return fmt.Sprintf(`{
				"Event": %q,
				"Date": %q,
				"User": { "Id": "external-user", "Name": "Viewer" },
				"Item": { "Id": "external-item", "Type": "Movie", "Name": "Movie", "ProviderIds": { "Tmdb": %q } }
			}`, event, at.Format(time.RFC3339Nano), tmdbID)
		}},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			suffix := uuid.NewString()
			var userID int
			if err := pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, "webhook-sync-"+suffix).Scan(&userID); err != nil {
				t.Fatal(err)
			}
			mediaItemID := "webhook-sync-movie-" + suffix
			tmdbID := "webhook-sync-" + suffix
			t.Cleanup(func() {
				_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID)
				_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, mediaItemID)
			})
			profileID := uuid.NewString()
			connectionID := uuid.NewString()
			for _, stmt := range []struct {
				sql  string
				args []any
			}{
				{`INSERT INTO user_profiles(id,user_id,name) VALUES($1,$2,'Viewer')`, []any{profileID, userID}},
				{`INSERT INTO media_items(content_id,type,title,status,tmdb_id) VALUES($1,'movie','Movie','matched',$2)`, []any{mediaItemID, tmdbID}},
				{`INSERT INTO webhook_sync_connections(id,user_id,provider,webhook_secret) VALUES($1,$2,$3,$4)`, []any{connectionID, userID, tc.provider, suffix}},
				{`INSERT INTO webhook_sync_profile_mappings(connection_id,external_user_id,external_user_name,silo_profile_id) VALUES($1,'external-user','Viewer',$2)`, []any{connectionID, profileID}},
			} {
				if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
					t.Fatalf("%s: %v", stmt.sql, err)
				}
			}
			mark := func(played bool, at time.Time) {
				t.Helper()
				req := httptest.NewRequest("POST", "/webhook", strings.NewReader(tc.payload(played, at, tmdbID)))
				req.Header.Set("Content-Type", "application/json")
				result, err := svc.ProcessWebhookBounded(ctx, suffix, req, 1<<20)
				if err != nil || result.Outcome != OutcomeApplied {
					t.Fatalf("mark played=%t at %s: outcome %q (%s), err %v; want applied", played, at.Format(time.RFC3339Nano), result.Outcome, result.Summary, err)
				}
			}

			second := time.Date(2026, 4, 7, 12, 0, 0, 0, time.UTC)
			mark(true, second.Add(-time.Minute))
			mark(false, second.Add(500*time.Millisecond))
			mark(true, second.Add(900*time.Millisecond))

			store, err := stores.ForUser(ctx, userID)
			if err != nil {
				t.Fatal(err)
			}
			if progress, err := store.GetProgress(ctx, profileID, mediaItemID); err != nil || progress == nil || !progress.Completed {
				t.Errorf("progress after unplayed then played in one second: %+v, err %v; want completed", progress, err)
			}
			history, err := store.ListCompletedHistoryItems(ctx, userstore.CompletedHistoryItemQuery{ProfileID: profileID, MediaItemIDs: []string{mediaItemID}})
			if err != nil || len(history) != 1 {
				t.Errorf("completed history after unplayed then played in one second: %+v, err %v; want the item", history, err)
			}
		})
	}
}

// A delivery whose text carries a NUL byte or invalid UTF-8 still gets its
// delivery-log row, and the connection's last error still updates. Postgres
// text and jsonb refuse both, so the stored text shows U+FFFD in their place.
// The invalid UTF-8 is a Plex lookup error for a Latin-1 body cut mid-rune.
func TestWebhookSyncStoresTextPostgresRefusesDB(t *testing.T) {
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
	svc := NewService(NewRepository(pool, cipher), historyimport.NewRepository(pool, cipher), pgstore.NewPostgresProvider(pool))

	suffix := uuid.NewString()
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, "webhook-sync-nul-"+suffix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })
	connectionID := uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO webhook_sync_connections(id,user_id,provider,webhook_secret) VALUES($1,$2,$3,$4)`, connectionID, userID, ProviderJellyfin, suffix); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.CreateEventLog(ctx, WebhookEventLog{
		ConnectionID: connectionID,
		RequestID:    "req\x00id",
		HTTPStatus:   400,
		Outcome:      OutcomeRejected,
		Summary:      "Rejected\x00delivery",
		ErrorMessage: "plex http 502: caf\xe9 \xe2\x82 invalid\x00payload",
		BodyExcerpt:  "{\"a\":\"\x00\xff\"",
		Attrs:        map[string]any{"event_kind": "Odd\x00Type", "user\x00agent": "curl"},
	}); err != nil {
		t.Fatalf("create event log with unstorable text: %v", err)
	}

	logs, _, err := svc.ListEventLogsPage(ctx, userID, connectionID, nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 1 {
		t.Fatalf("delivery log has %d rows, want 1", len(logs))
	}
	got := logs[0]
	if got.RequestID != "req�id" || got.Summary != "Rejected�delivery" || got.ErrorMessage != "plex http 502: caf� � invalid�payload" || got.BodyExcerpt != "{\"a\":\"��\"" {
		t.Errorf("stored text fields = %q, %q, %q, %q", got.RequestID, got.Summary, got.ErrorMessage, got.BodyExcerpt)
	}
	if got.Attrs["event_kind"] != "Odd�Type" || got.Attrs["user�agent"] != "curl" {
		t.Errorf("stored attrs = %#v", got.Attrs)
	}

	repo := NewRepository(pool, cipher)
	if err := repo.MarkWebhookError(ctx, connectionID, "fetching Plex metadata for 12\x003: plex http 502: caf\xe9 \xe2\x82"); err != nil {
		t.Fatalf("mark webhook error with unstorable text: %v", err)
	}
	conn, err := repo.GetConnection(ctx, userID, connectionID)
	if err != nil {
		t.Fatal(err)
	}
	if want := "fetching Plex metadata for 12�3: plex http 502: caf� �"; conn.LastWebhookErrorMessage != want {
		t.Errorf("last webhook error = %q, want %q", conn.LastWebhookErrorMessage, want)
	}

	// A user name keeps the delivery and is stored with U+FFFD. A user, item
	// or catalog provider ID is a lookup key, so a delivery carrying one
	// Postgres refuses is rejected as malformed rather than rewritten or
	// failed with a 500.
	deliver := func(userID, userName, itemID string, providerIDs map[string]string) (*ProcessWebhookResult, error) {
		payload, _ := json.Marshal(map[string]any{
			"notification_type": "UserDataSaved",
			"timestamp":         "2026-04-07T12:00:00Z",
			"user":              map[string]string{"id": userID, "name": userName},
			"item":              map[string]any{"id": itemID, "type": "Movie", "name": "Movie", "provider_ids": providerIDs},
			"user_data":         map[string]any{"save_reason": "TogglePlayed", "played": true},
		})
		req := httptest.NewRequest("POST", "/webhook", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		return svc.ProcessWebhookBounded(ctx, suffix, req, 1<<20)
	}
	if _, err := deliver("guest", "guest\x00two", "item", nil); err != nil {
		t.Fatalf("delivery with unstorable user name: %v", err)
	}
	mapping, err := repo.GetMappingByUser(ctx, connectionID, "guest")
	if err != nil || mapping == nil || mapping.ExternalUserName != "guest�two" {
		t.Errorf("seen user mapping = %+v, err %v; want name %q", mapping, err, "guest�two")
	}
	// Link guest to a profile so a provider ID would reach the catalog lookup.
	profileID := uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO user_profiles(id,user_id,name) VALUES($1,$2,'Guest')`, profileID, userID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE webhook_sync_profile_mappings SET silo_profile_id = $1 WHERE connection_id = $2 AND external_user_id = 'guest'`, profileID, connectionID); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		userID, itemID string
		providerIDs    map[string]string
	}{
		{userID: "gu\x00est", itemID: "item"},
		{userID: "guest", itemID: "it\x00em"},
		{userID: "guest", itemID: "item", providerIDs: map[string]string{"Tmdb": "3333\x0071", "Imdb": "tt1179933"}},
		{userID: "guest", itemID: "item", providerIDs: map[string]string{"Imdb": "tt11\x0079933"}},
		{userID: "guest", itemID: "item", providerIDs: map[string]string{"Tvdb": "81\x00189"}},
	} {
		result, err := deliver(tc.userID, "guest", tc.itemID, tc.providerIDs)
		if !errors.Is(err, ErrWebhookBody) || result == nil || result.Outcome != OutcomeRejected {
			t.Errorf("delivery with user ID %q, item ID %q, provider IDs %q: result %+v, err %v; want rejected with ErrWebhookBody", tc.userID, tc.itemID, tc.providerIDs, result, err)
		}
	}
}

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
	connectionID := uuid.NewString()
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO user_profiles(id,user_id,name) VALUES($1,$2,'Viewer')`, []any{profileID, userID}},
		{`INSERT INTO media_items(content_id,type,title,status,tmdb_id) VALUES($1,'movie','Movie','matched',$2)`, []any{mediaItemID, tmdbID}},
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
