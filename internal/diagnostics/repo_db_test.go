package diagnostics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// The row is gone once DeleteByID returns, so what it returns is the only record
// of which bundle to delete. It leaves the manifest out, which can be far larger
// to read than to store.
func TestDeleteByIDReturnsBlobLocationDB(t *testing.T) {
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

	var userID int
	name := fmt.Sprintf("diagnostics-delete-%d", time.Now().UnixNano())
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, name).Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })

	repo := NewPostgresRepository(pool)
	inserted, err := repo.InsertReceiving(ctx, InsertReceivingInput{
		UserID: userID, CapturedAt: time.Now(), ReportType: "manual", Platform: "ios", AppVersion: "1.2.3",
		Manifest: json.RawMessage(`{"report":{"app_build":"45"}}`),
	})
	if err != nil {
		t.Fatalf("insert report: %v", err)
	}
	if err := repo.MarkReady(ctx, inserted.ID, BlobInfo{Bucket: "bundles", Key: "reports/one.tar.gz", Bytes: 7, UncompressedBytes: 9, SHA256: "abc"}); err != nil {
		t.Fatalf("mark ready: %v", err)
	}

	deleted, err := repo.DeleteByID(ctx, inserted.ID)
	if err != nil {
		t.Fatalf("delete report: %v", err)
	}
	if deleted.ID != inserted.ID || deleted.UserID != userID || stringValue(deleted.BlobBucket) != "bundles" || stringValue(deleted.BlobKey) != "reports/one.tar.gz" {
		t.Fatalf("deleted report = %+v, want the stored bundle's location", deleted)
	}
	if deleted.Manifest != nil {
		t.Fatalf("delete read the manifest: %s", deleted.Manifest)
	}
	if _, err := repo.GetByID(ctx, inserted.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("read after delete: %v, want ErrNotFound", err)
	}
}
