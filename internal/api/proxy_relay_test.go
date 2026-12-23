package api

import (
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/proxyauth"
	"github.com/Silo-Server/silo-server/internal/proxyauth/proxyauthtest"
)

// The relay proof the authorize route mints is the one relay-permits checks,
// with the login it names read from the login sessions.
func TestRelayProofCheckerReadsTheAuthorizeRoutesProofs(t *testing.T) {
	proofs := proxyauth.NewRelayProofs(func() string { return proxyauthtest.Secret })
	proof, err := proofs.Mint(proxyauth.RelayProofClaims{
		ProxyID: proxyauthtest.ProxyID, PlaybackSessionID: proxyauthtest.SessionAllowed, TransportID: "transport-1",
		UserID: proxyauthtest.UserID, LoginSessionID: proxyauthtest.LoginValid, ExpiresAt: time.Now().Add(time.Minute).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	checker := relayProofChecker{proofs: proofs, logins: proxyauthtest.Logins{}}

	grant, err := checker.VerifyRelayProof(proof, proxyauthtest.ProxyID, proxyauthtest.SessionAllowed)
	want := nodecontrol.RelayGrant{TransportID: "transport-1", UserID: proxyauthtest.UserID, LoginSessionID: proxyauthtest.LoginValid}
	if err != nil || grant != want {
		t.Fatalf("grant = %+v, %v; want %+v", grant, err, want)
	}
	if _, err := checker.VerifyRelayProof(proof, proxyauthtest.OtherProxyID, proxyauthtest.SessionAllowed); !errors.Is(err, nodecontrol.ErrRelayProofScope) {
		t.Fatalf("another proxy's use of the proof: %v, want ErrRelayProofScope", err)
	}
	if _, err := checker.VerifyRelayProof(proof+"x", proxyauthtest.ProxyID, proxyauthtest.SessionAllowed); err == nil || errors.Is(err, nodecontrol.ErrRelayProofScope) {
		t.Fatalf("a changed proof: %v, want it not to verify", err)
	}

	for login, wantActive := range map[string]bool{proxyauthtest.LoginValid: true, proxyauthtest.LoginRevoked: false} {
		if active, err := checker.LoginActive(t.Context(), proxyauthtest.UserID, login); err != nil || active != wantActive {
			t.Errorf("login %s active = %v, %v; want %v", login, active, err, wantActive)
		}
	}
	if _, err := checker.LoginActive(t.Context(), proxyauthtest.UserID, proxyauthtest.LoginStoreDown); err == nil {
		t.Fatal("an unreadable login store read as an answer")
	}
}
