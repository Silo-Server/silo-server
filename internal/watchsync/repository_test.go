package watchsync

import (
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/secret"
)

func TestPluginCredentialBundleUsesConnectionIdentityAsAAD(t *testing.T) {
	cipher, err := secret.New([]byte("01234567890123456789012345678901"))
	if err != nil {
		t.Fatal(err)
	}
	repository := NewPostgresRepository(nil, cipher)
	input := Connection{
		Provider: "plugin:4:tracker", UserID: 7, ProfileID: "profile-a",
		AccessToken: testAccessToken,
	}
	encoded, err := repository.encodePluginCredentials(input)
	if err != nil {
		t.Fatal(err)
	}
	wrongIdentity := Connection{Provider: input.Provider, UserID: input.UserID, ProfileID: "profile-b"}
	if err := repository.decodePluginCredentials(&wrongIdentity, encoded); err == nil {
		t.Fatal("decodePluginCredentials with different profile identity succeeded")
	}
}

func TestFormerBuiltInConnectionKeepsTokenColumnsUntilRewritten(t *testing.T) {
	cipher, err := secret.New([]byte("01234567890123456789012345678901"))
	if err != nil {
		t.Fatal(err)
	}
	repository := NewPostgresRepository(nil, cipher)
	// A connection a former built-in provider wrote has no bundle, so reading it
	// keeps the tokens from the dedicated columns.
	conn := Connection{Provider: "trakt", UserID: 7, ProfileID: "profile", AccessToken: testAccessToken, RefreshToken: "refresh"}
	if err := repository.decodePluginCredentials(&conn, ""); err != nil {
		t.Fatal(err)
	}
	if conn.AccessToken != testAccessToken || conn.RefreshToken != "refresh" {
		t.Fatalf("tokens after empty bundle = %q/%q", conn.AccessToken, conn.RefreshToken)
	}
	// The next write stores the full bundle, so plugin-only fields survive.
	conn.SecretAttributes = map[string]string{"scope_hint": "sync"}
	encoded, err := repository.encodePluginCredentials(conn)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(encoded, "enc:v1:") {
		t.Fatalf("credential bundle = %q, want encrypted value", encoded)
	}
	reread := Connection{Provider: conn.Provider, UserID: conn.UserID, ProfileID: conn.ProfileID}
	if err := repository.decodePluginCredentials(&reread, encoded); err != nil {
		t.Fatal(err)
	}
	if reread.AccessToken != testAccessToken || reread.SecretAttributes["scope_hint"] != "sync" {
		t.Fatalf("decoded bundle = %#v", reread)
	}
}
