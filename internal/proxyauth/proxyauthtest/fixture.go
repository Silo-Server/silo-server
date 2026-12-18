// Package proxyauthtest is the decision table of proxyauth.Decide as test
// fixtures: in-memory stores and the requests every way of deciding a
// header-authenticated media request must answer alike, whether a proxy
// decides itself from the database or asks the core.
package proxyauthtest

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/proxyauth"
)

// Secret is the access-token secret of the fixture.
const Secret = "proxyauth-test-secret" //nolint:gosec // a test fixture's signing secret

// ProxyID is the proxy the fixture's grants egress through; OtherProxyID a
// sibling.
const (
	ProxyID      = 11
	OtherProxyID = 12
)

// Login sessions of the fixture.
const (
	LoginValid     = "login-1"
	LoginRevoked   = "login-revoked"
	LoginStoreDown = "login-store-down"
	// LoginHandoffOwn and LoginHandoffOther are remote-playback handoffs
	// bound to the grants' profile and to another.
	LoginHandoffOwn   = "handoff-own"
	LoginHandoffOther = "handoff-other"
)

// Playback sessions of the fixture.
const (
	SessionAllowed    = "play-1"
	SessionMissing    = "play-missing"
	SessionStoreDown  = "play-store-down"
	SessionDenied     = "play-denied"
	SessionAlias      = "play-alias" // its grant names SessionAliasEnded
	SessionAliasEnded = "play-alias-ended"
	SessionTransport  = "play-transport" // its grant's transport is TransportEnded
	TransportEnded    = "transport-ended"
	SessionOtherProxy = "play-other-proxy"
	SessionUnbound    = "play-unbound"
	SessionLegacy     = "play-legacy" // no route at all
	ProfileID         = "profile-1"
	UserID            = 7
	OtherUserID       = 8
)

// Grants is an in-memory proxy grant store. It implements both the
// fail-closed Get and the error-preserving Lookup, and fails for
// SessionStoreDown.
type Grants struct {
	mu    sync.Mutex
	Cards map[string]playback.RecipeCard
	// Reads counts Lookup and Get calls.
	Reads int
}

func (g *Grants) Lookup(_ context.Context, id string) (*playback.RecipeCard, bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.Reads++
	if id == SessionStoreDown {
		return nil, false, errors.New("dial tcp: connection refused")
	}
	card, ok := g.Cards[id]
	if !ok {
		return nil, false, nil
	}
	return &card, true, nil
}

func (g *Grants) Get(ctx context.Context, id string) (*playback.RecipeCard, bool) {
	card, ok, _ := g.Lookup(ctx, id)
	return card, ok
}

// Logins is an in-memory login session store.
type Logins struct{}

func (Logins) ActiveSession(_ context.Context, id string, _ int) (auth.SessionAuthority, bool, error) {
	switch id {
	case LoginStoreDown:
		return auth.SessionAuthority{}, false, errors.New("dial tcp: connection refused")
	case LoginHandoffOwn:
		return auth.SessionAuthority{Role: models.RoleUser, Purpose: models.SessionPurposeRemotePlayback, BoundProfileID: ProfileID}, true, nil
	case LoginHandoffOther:
		return auth.SessionAuthority{Role: models.RoleUser, Purpose: models.SessionPurposeRemotePlayback, BoundProfileID: "profile-2"}, true, nil
	}
	return auth.SessionAuthority{Role: models.RoleUser, Purpose: models.SessionPurposeAccount}, id == LoginValid, nil
}

// DeniedIDs are the ids the fixture's deny markers name.
var DeniedIDs = []string{SessionDenied, SessionAliasEnded, TransportEnded}

// Deny is an in-memory deny marker set.
type Deny map[string]bool

func (d Deny) Denied(_ context.Context, id string) bool { return d[id] }

// NewDeny returns the fixture's deny markers.
func NewDeny() Deny {
	d := Deny{}
	for _, id := range DeniedIDs {
		d[id] = true
	}
	return d
}

// Card is a direct-play grant of SessionAllowed's user and profile serving
// inputPath, egressing through ProxyID.
func Card(sessionID, inputPath string) playback.RecipeCard {
	return playback.RecipeCard{
		SessionID: sessionID, UserID: UserID, ProfileID: ProfileID, MediaFileID: 42,
		PlayMethod: playback.PlayDirect, InputPath: inputPath,
		RoutingWorkload:     string(noderouting.WorkloadDirectPlay),
		RoutingExecution:    string(noderouting.ExecutionNone),
		RoutingEgress:       string(noderouting.EgressProxy),
		RoutingEgressNodeID: ProxyID,
	}
}

// NewGrants returns the fixture's grant store, every grant serving
// inputPath.
func NewGrants(inputPath string) *Grants {
	cards := map[string]playback.RecipeCard{}
	for _, id := range []string{SessionAllowed, SessionDenied} {
		cards[id] = Card(id, inputPath)
	}
	cards[SessionAlias] = Card(SessionAliasEnded, inputPath)
	transport := Card(SessionTransport, inputPath)
	transport.TranscodeTransportID = TransportEnded
	cards[SessionTransport] = transport
	other := Card(SessionOtherProxy, inputPath)
	other.RoutingEgressNodeID = OtherProxyID
	cards[SessionOtherProxy] = other
	unbound := Card(SessionUnbound, inputPath)
	unbound.RoutingExecution = ""
	cards[SessionUnbound] = unbound
	legacy := Card(SessionLegacy, inputPath)
	legacy.RoutingWorkload, legacy.RoutingExecution, legacy.RoutingEgress, legacy.RoutingEgressNodeID = "", "", "", 0
	cards[SessionLegacy] = legacy
	return &Grants{Cards: cards}
}

// AccessToken is an access token of userID's login session loginID.
func AccessToken(t testing.TB, userID int, loginID string) string {
	t.Helper()
	token, err := auth.NewJWTService(Secret, time.Hour, time.Hour).GenerateAccessToken(userID, "user", loginID)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// Case is one row of the decision table.
type Case struct {
	Name    string
	Session string
	Token   func(t testing.TB) string
	// Status is the answer: 200 is allowed.
	Status     int
	Code       string
	RetryAfter int
}

func token(userID int, loginID string) func(testing.TB) string {
	return func(t testing.TB) string { return AccessToken(t, userID, loginID) }
}

// Cases is the decision table of proxyauth.Decide, for a proxy whose id is
// ProxyID. A grant that names no route at all (SessionLegacy) is not in it:
// Decide allows it, and the core then refuses to hand it to a proxy
// (BoundToProxy).
func Cases() []Case {
	return []Case{
		{Name: "allowed", Session: SessionAllowed, Token: token(UserID, LoginValid), Status: http.StatusOK},
		{Name: "handoff of the grant's profile", Session: SessionAllowed, Token: token(UserID, LoginHandoffOwn), Status: http.StatusOK},
		{Name: "token of another secret", Session: SessionAllowed, Token: func(t testing.TB) string {
			t.Helper()
			token, err := auth.NewJWTService("another-secret", time.Hour, time.Hour).GenerateAccessToken(UserID, "user", LoginValid)
			if err != nil {
				t.Fatal(err)
			}
			return token
		}, Status: http.StatusUnauthorized, Code: proxyauth.CodeUnauthorized},
		{Name: "refresh token", Session: SessionAllowed, Token: func(t testing.TB) string {
			t.Helper()
			token, err := auth.NewJWTService(Secret, time.Hour, time.Hour).GenerateRefreshToken(UserID, "user", LoginValid)
			if err != nil {
				t.Fatal(err)
			}
			return token
		}, Status: http.StatusUnauthorized, Code: proxyauth.CodeUnauthorized},
		{Name: "revoked login", Session: SessionAllowed, Token: token(UserID, LoginRevoked), Status: http.StatusUnauthorized, Code: proxyauth.CodeUnauthorized},
		{Name: "login store down", Session: SessionAllowed, Token: token(UserID, LoginStoreDown), Status: http.StatusServiceUnavailable, Code: proxyauth.CodeUnavailable, RetryAfter: auth.SessionCheckRetryAfterSeconds},
		{Name: "revoked login before a store failure", Session: SessionStoreDown, Token: token(UserID, LoginRevoked), Status: http.StatusUnauthorized, Code: proxyauth.CodeUnauthorized},
		{Name: "grant store down", Session: SessionStoreDown, Token: token(UserID, LoginValid), Status: http.StatusServiceUnavailable, Code: proxyauth.CodeUnavailable, RetryAfter: 1},
		{Name: "no grant", Session: SessionMissing, Token: token(UserID, LoginValid), Status: http.StatusNotFound, Code: proxyauth.CodeNotFound},
		{Name: "another user's session", Session: SessionAllowed, Token: token(OtherUserID, LoginValid), Status: http.StatusForbidden, Code: proxyauth.CodeForbidden},
		{Name: "handoff of another profile", Session: SessionAllowed, Token: token(UserID, LoginHandoffOther), Status: http.StatusForbidden, Code: proxyauth.CodeForbidden},
		{Name: "another user before a deny", Session: SessionDenied, Token: token(OtherUserID, LoginValid), Status: http.StatusForbidden, Code: proxyauth.CodeForbidden},
		{Name: "denied session", Session: SessionDenied, Token: token(UserID, LoginValid), Status: http.StatusGone, Code: proxyauth.CodeEnded},
		{Name: "grant's own session denied", Session: SessionAlias, Token: token(UserID, LoginValid), Status: http.StatusGone, Code: proxyauth.CodeEnded},
		{Name: "grant's transport denied", Session: SessionTransport, Token: token(UserID, LoginValid), Status: http.StatusGone, Code: proxyauth.CodeEnded},
		{Name: "bound to another proxy", Session: SessionOtherProxy, Token: token(UserID, LoginValid), Status: http.StatusServiceUnavailable, Code: proxyauth.CodeRoutingUnsatisfied},
		{Name: "incompletely bound", Session: SessionUnbound, Token: token(UserID, LoginValid), Status: http.StatusConflict, Code: proxyauth.CodeRouteUnbound},
	}
}
