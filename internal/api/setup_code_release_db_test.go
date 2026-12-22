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

// Setup codes ship in two releases: this one accepts them but issues none, so
// every server of a rolling upgrade to the release that issues them already
// understands them. On the real wiring the capability says so: setup codes
// are accepted (setup_code_sign_in) but not made (setup_codes). Only the PR
// that turns issuing on changes this test.
func TestSetupCodesNotIssuedInThisReleaseDB(t *testing.T) {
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
	cfg, err := config.LoadFromDB(nil)
	if err != nil {
		t.Fatal(err)
	}
	router := NewRouter(Dependencies{
		Config: cfg, DB: pool, SecretCipher: cipher, AppContext: t.Context(),
		ClientIPResolver: clientip.NewResolver(nil), NodeID: "setup-release-test",
		PublicURL: "https://silo.example.test",
	})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v2/auth/keys/capability", nil))
	var caps apiv2.AppKeyCapability
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &caps) != nil {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body)
	}
	if caps.SetupCodes || !caps.SetupCodeSignIn {
		t.Fatalf("setup_codes %v, setup_code_sign_in %v; want false and true in this release", caps.SetupCodes, caps.SetupCodeSignIn)
	}
}
