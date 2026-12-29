package handlers

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
)

// TestLiveViewerCarriesTheCredentialThatEndsIt pins what a live session is
// tied to: the login session of a signed-in request, and the API key of a
// request made with one, which has no login session. One of the two is
// always there for the fetch guard to check.
func TestLiveViewerCarriesTheCredentialThatEndsIt(t *testing.T) {
	scope := access.Scope{UserID: 7, ProfileID: "p"}
	signedIn := apimw.SetClaims(t.Context(), &auth.Claims{UserID: 7, TokenType: auth.TokenTypeAccess, SessionID: "login-1"})
	if v := tvLiveViewer(signedIn, scope, "tv"); v.LoginSessionID != "login-1" || v.APIKeyID != 0 || v.PlayerInstanceID != "tv" {
		t.Errorf("a signed-in request: %+v", v)
	}
	withKey := apimw.SetClaims(t.Context(), &auth.Claims{UserID: 7, APIKeyID: 42})
	if v := tvLiveViewer(withKey, scope, "tv"); v.LoginSessionID != "" || v.APIKeyID != 42 {
		t.Errorf("a request made with an API key: %+v", v)
	}
	if v := tvLiveViewer(t.Context(), scope, "tv"); v.LoginSessionID != "" || v.APIKeyID != 0 {
		t.Errorf("a request with no claims: %+v", v)
	}
}
