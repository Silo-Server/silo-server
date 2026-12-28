package auth

import (
	"context"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/Silo-Server/silo-server/internal/models"
)

// The claims Struct is the plugin's own: the host reads none of it. Above
// all a claims email_verified never verifies an email, since it would open
// email auto-match.
func TestExternalIdentityIgnoresClaims(t *testing.T) {
	identity, err := externalIdentityFromResponse(context.Background(), 3, &pluginv1.AuthenticateResponse{
		ExternalSubject: "subject",
		Email:           "bob@example.test",
		Claims: mustStruct(t, map[string]any{
			"iss": "https://legacy.example.test", "preferred_username": "bob", "email": "other@example.test", "email_verified": true,
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if identity.Issuer != "" || identity.Username != "" || identity.Email != "bob@example.test" || identity.emailVerified() {
		t.Fatalf("identity = %+v", identity)
	}
}

func TestUsableBreakGlass(t *testing.T) {
	base := models.User{BreakGlass: true, Role: models.RoleAdmin, Enabled: true, LocalPasswordLoginEnabled: true, PasswordHash: "$2a$stored"}
	if !usableBreakGlass(&base) {
		t.Fatal("usable account refused")
	}
	for name, mutate := range map[string]func(*models.User){
		"flag off":     func(u *models.User) { u.BreakGlass = false },
		"not admin":    func(u *models.User) { u.Role = models.RoleUser },
		"disabled":     func(u *models.User) { u.Enabled = false },
		"password off": func(u *models.User) { u.LocalPasswordLoginEnabled = false },
		"no password":  func(u *models.User) { u.PasswordHash = "" },
	} {
		user := base
		mutate(&user)
		if usableBreakGlass(&user) {
			t.Errorf("%s: counted as usable", name)
		}
	}
}

func mustStruct(t *testing.T, values map[string]any) *structpb.Struct {
	t.Helper()
	s, err := structpb.NewStruct(values)
	if err != nil {
		t.Fatal(err)
	}
	return s
}
