package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/secret"
)

// linkingRig is an OIDC server whose accounts can turn two-step sign-in on.
type linkingRig struct {
	*oauthDBRig
	steps *secondFactorEnv
}

func newLinkingRig(t *testing.T) *linkingRig {
	t.Helper()
	base := newOAuthDBRig(t)
	cipher, err := secret.New([]byte("second-factor-test-secret-0123456789ab"))
	if err != nil {
		t.Fatal(err)
	}
	rig := &linkingRig{oauthDBRig: base, steps: &secondFactorEnv{externalSignInEnv: base.env, svc: base.svc, now: time.Now()}}
	rig.steps.factors = NewSecondFactors(base.svc, cipher)
	rig.steps.factors.now = func() time.Time { return rig.steps.now }
	base.svc.SetSecondFactors(rig.steps.factors)
	return rig
}

// linkingNode is one server's OAuth handler with the check the router wires.
func (rig *linkingRig) linkingNode() *OAuthHandler {
	h := rig.node()
	h.deps.CheckLinking = rig.svc.CheckIdentityLinking
	return h
}

func (rig *linkingRig) resetSteps(t *testing.T, userID int) {
	t.Helper()
	admin := rig.env.localAccount(t, "reset-admin", models.RoleAdmin)
	if err := rig.steps.factors.Reset(WithClaims(t.Context(), rig.steps.session(t, admin)), SecondFactorReset{ActorID: admin.ID, UserID: userID}); err != nil {
		t.Fatal(err)
	}
}

// hookedUsers runs onRead once an account was read, as the password that
// confirms a link is checked.
type hookedUsers struct {
	OAuthUserReader
	onRead func()
}

func (u hookedUsers) GetByID(ctx context.Context, id int) (*models.User, error) {
	user, err := u.OAuthUserReader.GetByID(ctx, id)
	u.onRead()
	return user, err
}

// A linking flow belongs to the account as it was when its ticket was asked
// for. Turning two-step sign-in on, off or on again deletes the flows it can
// see, but one is out of sight while a server holds it: consumed by the
// callback, on its way from ticket to flow, or not stored yet. Wherever the
// change lands, the flow links nothing.
func TestLinkingFlowEndsWithASecondFactorChangeDB(t *testing.T) {
	const prefix = "/api/v2"
	native := func(ticket string) OAuthStartRequest {
		return OAuthStartRequest{Native: true, CodeChallenge: nativeChallenge, AppState: "s", LinkTicket: ticket}
	}
	for _, tc := range []struct {
		name string
		// enrolled: the account uses two-step sign-in when it asks for the
		// ticket.
		enrolled bool
		native   bool
		change   string // "enroll", "reset" or "enroll again"
		during   string // "ticket", "start" or "exchange"
	}{
		{name: "web, enrollment during the exchange", change: "enroll", during: "exchange"},
		{name: "web, reset during the exchange", enrolled: true, change: "reset", during: "exchange"},
		{name: "web, reset and enrollment during the exchange", enrolled: true, change: "enroll again", during: "exchange"},
		{name: "web, enrollment while the flow opens", change: "enroll", during: "start"},
		{name: "web, enrollment while the ticket is issued", change: "enroll", during: "ticket"},
		{name: "native, enrollment during the exchange", native: true, change: "enroll", during: "exchange"},
		{name: "native, reset and enrollment during the exchange", native: true, enrolled: true, change: "enroll again", during: "exchange"},
		{name: "native, enrollment while the flow opens", native: true, change: "enroll", during: "start"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newLinkingRig(t)
			node := rig.linkingNode()
			user := rig.env.localAccount(t, "linking", models.RoleUser)
			rig.plugin.subject = "https://id.example.test|" + rig.env.name("linking-sso")
			claims := rig.steps.session(t, user)
			if tc.enrolled {
				claims, _, _ = rig.steps.enroll(t, user, localTestPassword)
			}
			changed := false
			change := func() {
				if changed {
					return
				}
				changed = true
				if tc.change != "enroll" {
					rig.resetSteps(t, user.ID)
				}
				if tc.change != "reset" {
					// The session that turned it on is fresh, so only the flow
					// itself can refuse what that session goes on with.
					claims, _, _ = rig.steps.enroll(t, user, localTestPassword)
				}
			}
			switch tc.during {
			case "ticket":
				node.deps.Users = hookedUsers{node.deps.Users, change}
			case "start":
				rig.plugin.onInit = change
			case "exchange":
				rig.plugin.onExchange = change
			}

			ticket, err := node.IssueLinkTicket(WithClaims(t.Context(), claims), user.ID, rig.env.installationID, localTestPassword)
			if err != nil {
				t.Fatal(err)
			}
			if tc.native {
				code := rig.run(t, node, node, native(ticket.Ticket)).Query().Get("code")
				if code == "" {
					t.Fatal("the callback parked no link")
				}
				err := node.CompleteLink(WithClaims(t.Context(), claims), user.ID, code, nativeVerifier)
				if !errors.Is(err, ErrOAuthCompletionInvalid) {
					t.Errorf("complete link = %v, want ErrOAuthCompletionInvalid", err)
				}
			} else {
				started, err := node.StartLink(WithClaims(t.Context(), claims), user.ID, prefix, ticket.Ticket, "/settings/account")
				if err != nil {
					t.Fatal(err)
				}
				loc := rig.callback(t, node, started.Cookie)
				if loc.Query().Get("linked") != "" || loc.Query().Get("reason") != OAuthReasonSessionExpired {
					t.Errorf("callback went to %s, want reason %s", loc, OAuthReasonSessionExpired)
				}
			}
			if !changed {
				t.Fatal("the change never ran")
			}
			if rig.hasIdentity(t, rig.plugin.subject) {
				t.Error("a flow from before the change linked an identity")
			}
		})
	}
}

// An account that uses two-step sign-in links as before while nothing about
// it changes, on every way a flow travels.
func TestLinkingFlowOfAnEnrolledAccountDB(t *testing.T) {
	for _, kind := range []string{"web", "native", "native, started on another origin"} {
		t.Run(kind, func(t *testing.T) {
			rig := newLinkingRig(t)
			node := rig.linkingNode()
			user := rig.env.localAccount(t, "linking", models.RoleUser)
			rig.plugin.subject = "https://id.example.test|" + rig.env.name("linking-sso")
			claims, _, _ := rig.steps.enroll(t, user, localTestPassword)
			ctx := WithClaims(t.Context(), claims)
			ticket, err := node.IssueLinkTicket(ctx, user.ID, rig.env.installationID, localTestPassword)
			if err != nil {
				t.Fatal(err)
			}
			request := OAuthStartRequest{Native: true, CodeChallenge: nativeChallenge, AppState: "s", LinkTicket: ticket.Ticket}
			switch kind {
			case "web":
				started, err := node.StartLink(ctx, user.ID, "/api/v2", ticket.Ticket, "/settings/account")
				if err != nil {
					t.Fatal(err)
				}
				if loc := rig.callback(t, node, started.Cookie); loc.String() != "/settings/account?linked=1" {
					t.Fatalf("callback went to %s", loc)
				}
			case "native, started on another origin":
				request.InstallID, request.Prefix = rig.env.installationID, "/api/v2"
				w := httptest.NewRecorder()
				node.ServeStart(w, httptest.NewRequest(http.MethodGet, "http://10.0.0.5:8080/api/v2/auth/oauth/x/native/start", nil), request, "", 0)
				parked, err := url.Parse(w.Header().Get("Location"))
				if err != nil || parked.Query().Get(OAuthNativeFlowParameter) == "" {
					t.Fatalf("start went to %q", w.Header().Get("Location"))
				}
				request = OAuthStartRequest{Native: true, Flow: parked.Query().Get(OAuthNativeFlowParameter)}
				fallthrough
			default:
				code := rig.run(t, node, node, request).Query().Get("code")
				if err := node.CompleteLink(ctx, user.ID, code, nativeVerifier); err != nil {
					t.Fatalf("complete link: %v", err)
				}
			}
			if identity := rig.env.identityRow(t, rig.plugin.subject); identity.UserID != user.ID {
				t.Fatalf("identity linked to %d, want %d", identity.UserID, user.ID)
			}
		})
	}
}
