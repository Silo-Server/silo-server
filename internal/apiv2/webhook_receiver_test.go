package apiv2

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/webhooksync"
	"github.com/jackc/pgx/v5/pgxpool"
)

type webhookUnreadBody struct{ reads int }

func (b *webhookUnreadBody) Read([]byte) (int, error) { b.reads++; return 0, io.EOF }
func (*webhookUnreadBody) Close() error               { return nil }

func TestWebhookReceiverRealDeliveryDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	_, err = pool.Exec(t.Context(), `CREATE TEMP TABLE webhook_sync_connections (LIKE public.webhook_sync_connections INCLUDING DEFAULTS);
 CREATE TEMP TABLE webhook_sync_event_logs (LIKE public.webhook_sync_event_logs INCLUDING DEFAULTS);
 CREATE TEMP SEQUENCE receiver_log_ids;
 ALTER TABLE webhook_sync_event_logs ALTER COLUMN id SET DEFAULT nextval('receiver_log_ids');
 INSERT INTO webhook_sync_connections(id,user_id,provider,webhook_secret) VALUES('00000000-0000-4000-8000-000000000001',1,'plex','receiver-secret');`)
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := secret.New([]byte("synthetic-webhook-receiver-test-key-material"))
	if err != nil {
		t.Fatal(err)
	}
	app := handlers.NewWebhookSyncHandler(webhooksync.NewService(webhooksync.NewRepository(pool, cipher), nil, nil), nil)
	deps := pilotDeps(nil, nil)
	deps.WebhookReceiver = app
	h := newTestHandler(t, deps)
	var payload bytes.Buffer
	form := multipart.NewWriter(&payload)
	if err := form.WriteField("payload", `{"event":"media.resume","Account":{"id":1},"Metadata":{"ratingKey":"1","type":"movie"}}`); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		// The NUL byte reaches the logged excerpt, which Postgres text refuses.
		{"ignored", payload.String(), 204}, {"malformed", "invalid\x00multipart", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			{
				path := Prefix + "/webhook-sync/webhooks/receiver-secret"
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(tc.body))
				req.Header.Set("Content-Type", form.FormDataContentType())
				req.Header.Set("Authorization", "Bearer irrelevant-invalid-token")
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != tc.status {
					t.Fatalf("%d %s", rec.Code, rec.Body)
				}
				if rec.Header().Get("Cache-Control") != "no-store" || strings.Contains(rec.Body.String(), "receiver-secret") {
					t.Fatal("unsafe response", rec.Header(), rec.Body)
				}
				if tc.status == 204 && rec.Body.Len() != 0 {
					t.Fatal("ack has body")
				}
			}
		})
	}
	var logs int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM webhook_sync_event_logs").Scan(&logs); err != nil || logs != 2 {
		t.Fatal(logs, err)
	}
	var pattern string
	if err := pool.QueryRow(t.Context(), "SELECT attrs->>'path_pattern' FROM webhook_sync_event_logs ORDER BY id DESC LIMIT 1").Scan(&pattern); err != nil || pattern != Prefix+"/webhook-sync/webhooks/{secret}" {
		t.Fatal(pattern, err)
	}
	// A delivery for another Plex server says nothing about this connection.
	// Retain both the previous failure and the original receipt time.
	if _, err := pool.Exec(t.Context(), `UPDATE webhook_sync_connections SET server_id='home',
		last_webhook_received_at='2026-01-01 UTC', last_webhook_error_at='2026-01-02 UTC',
		last_webhook_error_message='lookup failed'`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		payload string
		status  int
	}{
		{`{"event":"media.scrobble","Server":{"uuid":"other"},"Account":{"id":1},"Metadata":{"ratingKey":"1","type":"movie"}}`, 204},
		{`{"event":"media.scrobble","Server":{"uuid":"other"}}`, 400},
		{`{"event":"media.scrobble","Server":{"uuid":"other"},"Account":{"id":"invalid"}}`, 400},
	} {
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		if err := form.WriteField("payload", tc.payload); err != nil {
			t.Fatal(err)
		}
		if err := form.Close(); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, Prefix+"/webhook-sync/webhooks/receiver-secret", &body)
		req.Header.Set("Content-Type", form.FormDataContentType())
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Errorf("foreign event status = %d, want %d", rec.Code, tc.status)
		}
		var unchanged bool
		if err := pool.QueryRow(t.Context(), `SELECT last_webhook_received_at='2026-01-01 UTC'
			AND last_webhook_error_at='2026-01-02 UTC' AND last_webhook_error_message='lookup failed'
			FROM webhook_sync_connections`).Scan(&unchanged); err != nil || !unchanged {
			t.Errorf("foreign event changed connection health: %v", err)
		}
	}
	// Invalid proof is rejected without reading even an unknown-length body.
	unread := new(webhookUnreadBody)
	req := httptest.NewRequest(http.MethodPost, Prefix+"/webhook-sync/webhooks/invalid", unread)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 404 || unread.reads != 0 {
		t.Fatal(rec.Code, unread.reads)
	}
	// Oversize suffix cannot follow a valid JSON prefix into provider side effects.
	if _, err := pool.Exec(t.Context(), "UPDATE webhook_sync_connections SET provider='jellyfin',last_webhook_received_at=NULL"); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodPost, Prefix+"/webhook-sync/webhooks/receiver-secret", strings.NewReader(`{}`+strings.Repeat(" ", int(webhookDeliveryLimit))))
	req.ContentLength = -1
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 413 {
		t.Fatal(rec.Code, rec.Body)
	}
	var untouched bool
	if err := pool.QueryRow(t.Context(), "SELECT last_webhook_received_at IS NULL FROM webhook_sync_connections").Scan(&untouched); err != nil || !untouched {
		t.Fatal(untouched, err)
	}
	var status int
	if err := pool.QueryRow(t.Context(), "SELECT http_status FROM webhook_sync_event_logs ORDER BY id DESC LIMIT 1").Scan(&status); err != nil || status != 413 {
		t.Fatal(status, err)
	}
	// Exact body boundary is accepted; one byte over is rejected before parsing.
	for _, delta := range []int{0, 1} {
		ignored := `{"notification_type":"Generic"}`
		body := ignored + strings.Repeat(" ", int(webhookDeliveryLimit)-len(ignored)+delta)
		req = httptest.NewRequest(http.MethodPost, Prefix+"/webhook-sync/webhooks/receiver-secret", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		want := 204
		if delta > 0 {
			want = 413
		}
		if rec.Code != want {
			t.Fatal(delta, rec.Code, rec.Body)
		}
	}
	// Multipart cleanup also removes files spilled by an upstream parser.
	if _, err := pool.Exec(t.Context(), "UPDATE webhook_sync_connections SET provider='plex'"); err != nil {
		t.Fatal(err)
	}
	var diskBody bytes.Buffer
	diskForm := multipart.NewWriter(&diskBody)
	if err := diskForm.WriteField("payload", `{"event":"media.resume","Account":{"id":1},"Metadata":{"ratingKey":"1","type":"movie"}}`); err != nil {
		t.Fatal(err)
	}
	part, err := diskForm.CreateFormFile("thumb", "test.bin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(bytes.Repeat([]byte("x"), 64)); err != nil {
		t.Fatal(err)
	}
	if err := diskForm.Close(); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodPost, Prefix+"/webhook-sync/webhooks/receiver-secret", bytes.NewReader(diskBody.Bytes()))
	req.Header.Set("Content-Type", diskForm.FormDataContentType())
	if err := req.ParseMultipartForm(0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = req.MultipartForm.RemoveAll() })
	diskFile, err := req.MultipartForm.File["thumb"][0].Open()
	if err != nil {
		t.Fatal(err)
	}
	diskPath := diskFile.(*os.File).Name()
	_ = diskFile.Close()
	req.Body = io.NopCloser(bytes.NewReader(diskBody.Bytes()))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 204 {
		t.Fatal(rec.Code, rec.Body)
	}
	if _, err := os.Stat(diskPath); !os.IsNotExist(err) {
		t.Fatal("multipart file remains", err)
	}
	// Rotation immediately makes the old URL invalid, without an ambient-session fallback.
	if _, err := pool.Exec(t.Context(), "UPDATE webhook_sync_connections SET webhook_secret='rotated-secret'"); err != nil {
		t.Fatal(err)
	}
	requireProblem(t, do(t, h, http.MethodPost, Prefix+"/webhook-sync/webhooks/receiver-secret", `{}`, bearer(memberToken)), TypeNotFound)
}

func (f *fakeWebhookManagement) RotateWebhookConnection(context.Context, int, string) (*webhooksync.RotateWebhookResult, error) {
	f.calls++
	return &webhooksync.RotateWebhookResult{WebhookURL: "/api/v2/webhook-sync/webhooks/new-secret"}, nil
}
