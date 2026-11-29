package webhooksync

import (
	"context"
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

// A delivery whose body or parsed fields carry a NUL byte still gets its
// delivery-log row. Postgres text and jsonb refuse 0x00, so the stored row
// shows U+FFFD where the NUL was.
func TestCreateEventLogKeepsDeliveriesWithNULBytesDB(t *testing.T) {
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
		ErrorMessage: "invalid\x00payload",
		BodyExcerpt:  "{\"a\":\"\x00\"",
		Attrs:        map[string]any{"event_kind": "Odd\x00Type", "user\x00agent": "curl"},
	}); err != nil {
		t.Fatalf("create event log with NUL bytes: %v", err)
	}

	logs, _, err := svc.ListEventLogsPage(ctx, userID, connectionID, nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 1 {
		t.Fatalf("delivery log has %d rows, want 1", len(logs))
	}
	got := logs[0]
	if got.RequestID != "req�id" || got.Summary != "Rejected�delivery" || got.ErrorMessage != "invalid�payload" || got.BodyExcerpt != "{\"a\":\"�\"" {
		t.Errorf("stored text fields = %q, %q, %q, %q", got.RequestID, got.Summary, got.ErrorMessage, got.BodyExcerpt)
	}
	if got.Attrs["event_kind"] != "Odd�Type" || got.Attrs["user�agent"] != "curl" {
		t.Errorf("stored attrs = %#v", got.Attrs)
	}
}

// A provider's error text that isn't valid UTF-8, such as a Plex error body
// cut inside a character at its size limit, still gets the delivery its log
// row and updates the connection's last error. Postgres refuses invalid
// UTF-8 and NUL bytes in text, so those bytes are stored as U+FFFD (#5518).
func TestWebhookErrorTextPostgresRefusesIsKeptDB(t *testing.T) {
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
	repo := NewRepository(pool, cipher)
	svc := NewService(repo, historyimport.NewRepository(pool, cipher), pgstore.NewPostgresProvider(pool))

	suffix := uuid.NewString()
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, "webhook-sync-utf8-"+suffix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })
	connectionID := uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO webhook_sync_connections(id,user_id,provider,webhook_secret) VALUES($1,$2,$3,$4)`, connectionID, userID, ProviderPlex, suffix); err != nil {
		t.Fatal(err)
	}

	// A Latin-1 error body, cut inside a UTF-8 sequence at the limit.
	const plexError = "fetching Plex metadata for 123: plex http 502: caf\xe9 \xe2\x82"
	const stored = "fetching Plex metadata for 123: plex http 502: caf� �"
	if _, err := svc.CreateEventLog(ctx, WebhookEventLog{
		ConnectionID: connectionID,
		HTTPStatus:   502,
		Outcome:      OutcomeError,
		ErrorMessage: plexError,
	}); err != nil {
		t.Fatalf("create event log with invalid UTF-8: %v", err)
	}
	logs, _, err := svc.ListEventLogsPage(ctx, userID, connectionID, nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 1 || logs[0].ErrorMessage != stored {
		t.Fatalf("delivery log = %+v, want one row with %q", logs, stored)
	}

	for _, c := range []struct{ message, want string }{
		{plexError, stored},
		{"plex http 404: rating key \x00", "plex http 404: rating key �"},
	} {
		if err := repo.MarkWebhookError(ctx, connectionID, c.message); err != nil {
			t.Fatalf("mark webhook error %q: %v", c.message, err)
		}
		var got string
		if err := pool.QueryRow(ctx, `SELECT last_webhook_error_message FROM webhook_sync_connections WHERE id = $1`, connectionID).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != c.want {
			t.Errorf("last error = %q, want %q", got, c.want)
		}
	}
}
