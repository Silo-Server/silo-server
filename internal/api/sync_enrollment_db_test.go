package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/apiv2"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/secret"
)

// Exercise the real listener wiring, including a client revalidating its
// cached capabilities after the operator enables or withdraws enrollment.
func TestSyncEnrollmentStartupDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	cipher, err := secret.New(bytes.Repeat([]byte{0}, secret.MinMasterKeyLen))
	if err != nil {
		t.Fatal(err)
	}

	var etag string
	for _, enabled := range []bool{false, true, false} {
		cfg, err := config.LoadFromDB(nil)
		if err != nil {
			t.Fatal(err)
		}
		cfg.SyncEnabled = enabled
		router := NewRouter(Dependencies{
			Config: cfg, DB: pool, SecretCipher: cipher, AppContext: t.Context(),
			ClientIPResolver: clientip.NewResolver(nil), NodeID: "sync-test",
			PublicURL: "https://silo.example.test",
		})
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v2/auth/keys/capability", nil)
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		var caps apiv2.AppKeyCapability
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &caps) != nil {
			t.Fatalf("enrollment %t: status %d, body %s", enabled, rec.Code, rec.Body)
		}
		if caps.State != apiv2.StateAvailable || !caps.SignIn || !caps.Introduce ||
			caps.Enroll != enabled || caps.AppCodes != enabled || caps.Grants != enabled {
			t.Fatalf("enrollment %t: unexpected capability %s", enabled, rec.Body)
		}
		etag = rec.Header().Get("ETag")
	}
}
