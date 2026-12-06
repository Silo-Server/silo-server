package blobstore_test

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/s3client"
	"github.com/Silo-Server/silo-server/internal/serversettings"
)

// overrideDB opens the test database and returns a context and the real
// settings repository, with the override row removed before and after.
func overrideDB(t *testing.T) (context.Context, *serversettings.ServerSettingsRepo) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	deleteRow := func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM server_settings WHERE key = $1`, blobstore.ResponseOverrideSettingKey)
	}
	deleteRow()
	t.Cleanup(deleteRow)
	return ctx, serversettings.NewServerSettingsRepo(pool)
}

// overrideDBClient returns a client; every call gives the same fingerprint.
func overrideDBClient() *s3client.Client {
	return s3client.NewClient(s3client.BucketConfig{
		Endpoint: "https://s3.example.test", Region: "us-east-1", Bucket: "artwork",
		PathStyle: true, AccessKey: "test", SecretKey: "test-secret",
	})
}

func overrideRow(ctx context.Context, t *testing.T, repo *serversettings.ServerSettingsRepo) map[string]string {
	t.Helper()
	value, err := repo.Get(ctx, blobstore.ResponseOverrideSettingKey)
	if err != nil {
		t.Fatal(err)
	}
	var row map[string]string
	if err := json.Unmarshal([]byte(value), &row); err != nil {
		t.Fatalf("row %q is not a JSON object of strings: %v", value, err)
	}
	return row
}

// Two replicas read the row as absent and finish their checks with
// different results before either publishes. The first publication stays and
// the second replica adopts it, so both sign the same links.
func TestResponseOverrideFirstResultWinsDB(t *testing.T) {
	ctx, repo := overrideDB(t)
	clientA, clientB := overrideDBClient(), overrideDBClient()
	a, _ := blobstore.NewResponseOverrideWorker(clientA, repo, "pass")
	b, _ := blobstore.NewResponseOverrideWorker(clientB, repo, "fail")
	if a.Fingerprint() != b.Fingerprint() {
		t.Fatal("the two replicas file their entries under different fingerprints")
	}

	for name, worker := range map[string]*blobstore.ResponseOverrideWorker{"A": a, "B": b} {
		entry, err := worker.ReadRecorded(ctx)
		if err != nil || entry != "" {
			t.Fatalf("replica %s read entry %q, error %v, want an absent row", name, entry, err)
		}
	}
	resultA, resultB := a.Check(ctx), b.Check(ctx)
	if resultA != "pass" || resultB != "fail" {
		t.Fatalf("checks = %q and %q, want pass and fail", resultA, resultB)
	}

	if err := a.Settle(ctx, resultA); err != nil {
		t.Fatalf("replica A publishes: %v", err)
	}
	if err := b.Settle(ctx, resultB); err != nil {
		t.Fatalf("replica B publishes: %v", err)
	}

	if got, want := overrideRow(ctx, t, repo), map[string]string{a.Fingerprint(): "pass"}; !maps.Equal(got, want) {
		t.Fatalf("committed row = %v, want %v", got, want)
	}
	if !clientA.ResponseOverride() || !clientB.ResponseOverride() {
		t.Fatalf("flags after both publications: A %v, B %v, want both on", clientA.ResponseOverride(), clientB.ResponseOverride())
	}
}

func TestResponseOverrideKeepsOtherFingerprintsDB(t *testing.T) {
	ctx, repo := overrideDB(t)
	seed := map[string]string{"another-store": "pass", "third-store": "fail"}
	raw, err := json.Marshal(seed)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Set(ctx, blobstore.ResponseOverrideSettingKey, string(raw)); err != nil {
		t.Fatal(err)
	}
	worker, _ := blobstore.NewResponseOverrideWorker(overrideDBClient(), repo, "fail")

	if err := worker.Settle(ctx, "fail"); err != nil {
		t.Fatal(err)
	}

	want := map[string]string{"another-store": "pass", "third-store": "fail", worker.Fingerprint(): "fail"}
	if got := overrideRow(ctx, t, repo); !maps.Equal(got, want) {
		t.Fatalf("committed row = %v, want %v", got, want)
	}
}

func TestResponseOverrideUnreadableRowRunsCheckDB(t *testing.T) {
	ctx, repo := overrideDB(t)
	if err := repo.Set(ctx, blobstore.ResponseOverrideSettingKey, "{not json"); err != nil {
		t.Fatal(err)
	}
	client := overrideDBClient()
	worker, checks := blobstore.NewResponseOverrideWorker(client, repo, "pass")

	entry, err := worker.ReadRecorded(ctx)
	if err != nil || entry != "" {
		t.Fatalf("read entry %q, error %v, want no entry and no error from an unreadable row", entry, err)
	}
	if client.ResponseOverride() {
		t.Fatal("the override is on after reading an unreadable row")
	}

	if !worker.Attempt(ctx) {
		t.Fatal("the attempt did not finish")
	}

	if n := checks.Load(); n != 1 {
		t.Fatalf("checks = %d, want 1", n)
	}
	if got, want := overrideRow(ctx, t, repo), map[string]string{worker.Fingerprint(): "pass"}; !maps.Equal(got, want) {
		t.Fatalf("committed row = %v, want only this fingerprint: %v", got, want)
	}
	if !client.ResponseOverride() {
		t.Fatal("the override is off after a published pass")
	}
}
