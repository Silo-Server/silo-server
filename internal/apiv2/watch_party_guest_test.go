package apiv2

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/watchtogether"
)

const (
	liveGuestPass  = "wpg_live"
	endedGuestPass = "wpg_ended"
)

// fakePartyGuests has one live and one ended guest. hostErr answers every host
// operation.
type fakePartyGuests struct {
	entered  int
	hostErr  error
	claimErr error
	allowed  bool
}

func (f *fakePartyGuests) AuthenticateGuest(_ context.Context, pass string) (watchtogether.GuestPrincipal, error) {
	guest := watchtogether.GuestPrincipal{GuestID: "guest", RoomID: "room", DisplayName: "Alex"}
	switch pass {
	case liveGuestPass:
		return guest, nil
	case endedGuestPass:
		return watchtogether.GuestPrincipal{}, &watchtogether.GuestEndedError{Reason: watchtogether.GuestEndRemoved, Guest: guest}
	}
	return watchtogether.GuestPrincipal{}, watchtogether.ErrGuestUnknown
}

func (f *fakePartyGuests) LookupWatchPartyGuestInvite(context.Context, string) (handlers.PartyGuestInviteView, error) {
	f.entered++
	return handlers.PartyGuestInviteView{}, watchtogether.ErrGuestInviteInvalid
}

func (f *fakePartyGuests) ClaimWatchPartyGuestInvite(_ context.Context, _, _, name string) (watchtogether.GuestPrincipal, error) {
	f.entered++
	return watchtogether.GuestPrincipal{GuestID: "guest", RoomID: "room", DisplayName: name}, f.claimErr
}

func (f *fakePartyGuests) WatchPartyGuestSession(context.Context, watchtogether.GuestPrincipal) (handlers.PartyGuestSessionView, error) {
	return handlers.PartyGuestSessionView{Room: watchtogether.GuestSnapshot{RoomID: "room"}}, nil
}

func (f *fakePartyGuests) LeaveWatchPartyAsGuest(context.Context, watchtogether.GuestPrincipal) error {
	return nil
}

func (f *fakePartyGuests) MintWatchPartyGuestSocket(context.Context, watchtogether.GuestPrincipal) (string, time.Time, error) {
	return "ticket", time.Now().Add(time.Minute), nil
}

func (f *fakePartyGuests) ServeHTTP(http.ResponseWriter, *http.Request) { panic("unused") }

func (f *fakePartyGuests) CreateWatchPartyGuestInvite(_ context.Context, _ string, _ int, _ string, reusable bool) (watchtogether.GuestInvite, error) {
	now := time.Now()
	return watchtogether.GuestInvite{Guest: watchtogether.GuestView{ID: "guest", State: watchtogether.GuestStateInvited, Reusable: reusable, CreatedAt: now, ExpiresAt: now}, Token: "wpi_token"}, f.hostErr
}

func (f *fakePartyGuests) ListWatchPartyGuests(context.Context, string, int, string) ([]watchtogether.GuestView, int, error) {
	return nil, 4, f.hostErr
}

func (f *fakePartyGuests) EndWatchPartyGuest(context.Context, string, int, string, string) error {
	return f.hostErr
}

func (f *fakePartyGuests) WatchPartyGuestInvitesAvailable(context.Context, int) (bool, int, error) {
	if !f.allowed {
		return false, 0, nil
	}
	return true, 4, nil
}

func partyGuestHandler(t *testing.T, f *fakePartyGuests, demo bool) http.Handler {
	t.Helper()
	deps := parityDeps(demo)
	deps.WatchTogetherCapability = &fakeWatchTogetherCapability{available: true}
	wireWatchTogetherCapabilityFakes(&deps)
	deps.WatchTogetherGuests, deps.WatchPartyGuest, deps.PartyGuestAuth = f, f, apimw.NewPartyGuestAuth(f)
	return newTestHandler(t, deps)
}

// A guest's session takes a guest's pass in the header and nothing else, and
// tells a guest whose place has ended why.
func TestWatchPartyGuestCredential(t *testing.T) {
	h := partyGuestHandler(t, new(fakePartyGuests), false)
	const session, ticket = Prefix + "/watch-party-guest/session", Prefix + "/watch-party-guest/ws-ticket"
	for _, op := range []struct{ method, path string }{{http.MethodGet, session}, {http.MethodDelete, session}, {http.MethodPost, ticket}} {
		if rec := do(t, h, op.method, op.path, "", bearer(liveGuestPass)); rec.Code >= 300 {
			t.Fatalf("%s %s with a pass: %d %s", op.method, op.path, rec.Code, rec.Body)
		}
		for name, request := range map[string]struct {
			query   string
			headers map[string]string
			want    ProblemType
		}{
			"no credential": {want: TypeAuthenticationRequired},
			"pass in URL":   {query: "?token=" + liveGuestPass, want: TypeAuthenticationRequired},
			"account":       {headers: with(bearer(memberToken), "X-Profile-Id", "p-owner"), want: TypeInvalidToken},
			"API key":       {headers: bearer(apiKeyToken), want: TypeInvalidToken},
		} {
			rec := do(t, h, op.method, op.path+request.query, "", request.headers)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s %s, %s: %d %s", op.method, op.path, name, rec.Code, rec.Body)
			}
			requireProblem(t, rec, request.want)
		}
	}
	for _, op := range []struct{ method, path string }{{http.MethodGet, session}, {http.MethodPost, ticket}} {
		rec := do(t, h, op.method, op.path, "", bearer(endedGuestPass))
		requireProblem(t, rec, TypeWatchPartyGuestEnded)
		var problem struct {
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &problem); err != nil || problem.Reason != watchtogether.GuestEndRemoved {
			t.Fatalf("reason %q %v", problem.Reason, err)
		}
	}
	if rec := do(t, h, http.MethodDelete, session, "", bearer(endedGuestPass)); rec.Code != http.StatusNoContent {
		t.Fatalf("leaving again: %d %s", rec.Code, rec.Body)
	}
}

// Input that cannot be a claim is refused before the invitation is touched.
func TestWatchPartyGuestEntryInput(t *testing.T) {
	f := new(fakePartyGuests)
	h := partyGuestHandler(t, f, false)
	pass := "wpg_" + base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	claim := func(pass, name string) string {
		body, _ := json.Marshal(map[string]string{"invite_token": "wpi_x", "guest_pass": pass, "display_name": name})
		return string(body)
	}
	for name, request := range map[string]struct{ path, body string }{
		"lookup without a token":       {"/lookup", `{}`},
		"lookup with a list":           {"/lookup", `{"invite_token":[["wpi_x"]]}`},
		"lookup with a number":         {"/lookup", `{"invite_token":7}`},
		"lookup with null":             {"/lookup", `{"invite_token":null}`},
		"lookup body is a list":        {"/lookup", `[[]]`},
		"lookup body is not JSON":      {"/lookup", `{"invite_token":`},
		"lookup too long":              {"/lookup", `{"invite_token":"` + strings.Repeat("a", 2000) + `"}`},
		"claim without a pass":         {"/claim", `{"invite_token":"wpi_x","display_name":"Alex"}`},
		"claim without an invitation":  {"/claim", `{"guest_pass":"` + pass + `","display_name":"Alex"}`},
		"claim without a name":         {"/claim", `{"invite_token":"wpi_x","guest_pass":"` + pass + `"}`},
		"claim with a nested name":     {"/claim", `{"invite_token":"wpi_x","guest_pass":"` + pass + `","display_name":["Alex"]}`},
		"claim with a short pass":      {"/claim", claim("wpg_short", "Alex")},
		"claim with an invite as pass": {"/claim", claim(strings.Replace(pass, "wpg_", "wpi_", 1), "Alex")},
		"claim with a blank name":      {"/claim", claim(pass, " \u200b\n ")},
		"claim with a long name":       {"/claim", claim(pass, strings.Repeat("é", 41))},
	} {
		if rec := do(t, h, http.MethodPost, Prefix+"/watch-party-guest"+request.path, request.body, nil); rec.Code < 400 || rec.Code >= 500 || f.entered != 0 {
			t.Errorf("%s: %d %s, service called %d times", name, rec.Code, rec.Body, f.entered)
		}
	}
	rec := do(t, h, http.MethodPost, Prefix+"/watch-party-guest/claim", claim(pass, "  "+strings.Repeat("é", 40)+"\u0000 "), nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"`+strings.Repeat("é", 40)+`"`) {
		t.Fatalf("40 characters: %d %s", rec.Code, rec.Body)
	}
	requireProblem(t, do(t, h, http.MethodPost, Prefix+"/watch-party-guest/lookup", `{"invite_token":"wpi_x"}`, nil), TypeWatchPartyInviteInvalid)
	f.claimErr = watchtogether.ErrGuestLimit
	requireProblem(t, do(t, h, http.MethodPost, Prefix+"/watch-party-guest/claim", claim(pass, "Alex"), nil), TypeWatchPartyGuestLimit)
}

func TestWatchTogetherGuestHostRefusals(t *testing.T) {
	f := new(fakePartyGuests)
	h := partyGuestHandler(t, f, false)
	host := with(bearer(memberToken), "X-Profile-Id", "p-owner")
	const root = Prefix + "/watch-together/rooms/room"
	for _, test := range []struct {
		err  error
		want ProblemType
	}{
		{watchtogether.ErrRoomForbidden, TypePermissionDenied},
		{watchtogether.ErrRoomNotFound, TypeNotFound},
		{watchtogether.ErrRoomClosed, TypeConflict},
		{watchtogether.ErrGuestsDisabled, TypeCapabilityDisabled},
		{watchtogether.ErrGuestsNotAllowed, TypeNotPermitted},
		{watchtogether.ErrGuestLimit, TypeWatchPartyGuestLimit},
		{watchtogether.ErrGuestNotFound, TypeNotFound},
	} {
		f.hostErr = test.err
		requireProblem(t, do(t, h, http.MethodPost, root+"/guest-invites", "", host), test.want)
	}
	f.hostErr = nil
	for body, reusable := range map[string]string{"": "false", `{}`: "false", `{"reusable":false}`: "false", `{"reusable":true}`: "true"} {
		rec := do(t, h, http.MethodPost, root+"/guest-invites", body, host)
		if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"invite_path":"/party-guest#wpi_token"`) || !strings.Contains(rec.Body.String(), `"reusable":`+reusable) {
			t.Fatalf("invite %s: %d %s", body, rec.Code, rec.Body)
		}
	}
	for _, body := range []string{`{"reusable":"yes"}`, `{"reusable":[true]}`, `[]`, `{"reusable":`} {
		if rec := do(t, h, http.MethodPost, root+"/guest-invites", body, host); rec.Code < 400 || rec.Code >= 500 {
			t.Errorf("invite %s: %d %s", body, rec.Code, rec.Body)
		}
	}
	for _, op := range []struct{ method, path string }{
		{http.MethodPost, "/guest-invites"}, {http.MethodGet, "/guests"}, {http.MethodDelete, "/guests/guest"},
	} {
		app := with(bearer(grantedAppToken), "X-Profile-Id", "p-owner")
		if rec := do(t, h, op.method, root+op.path, "", app); rec.Code != http.StatusForbidden {
			t.Errorf("another app, %s %s: %d %s", op.method, op.path, rec.Code, rec.Body)
		}
		if rec := do(t, h, op.method, root+op.path, "", bearer(liveGuestPass)); rec.Code != http.StatusUnauthorized {
			t.Errorf("a guest, %s %s: %d %s", op.method, op.path, rec.Code, rec.Body)
		}
	}
}

// The web app offers the invitation only to who can make one.
func TestWatchTogetherCapabilityOffersGuestInvites(t *testing.T) {
	for name, test := range map[string]struct {
		allowed, demo bool
		token         string
		want          bool
	}{
		"allowed":     {true, false, liveMemberToken, true},
		"not allowed": {false, false, liveMemberToken, false},
		"demo":        {true, true, liveMemberToken, false},
		"another app": {true, false, liveGrantedAppToken, false},
	} {
		rec := do(t, partyGuestHandler(t, &fakePartyGuests{allowed: test.allowed}, test.demo), http.MethodGet, Prefix+"/watch-together/capabilities", "", bearer(test.token))
		var body WatchTogetherCapabilities
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body)
		}
		if body.GuestInvites != test.want || (body.MaxGuests > 0) != test.want {
			t.Errorf("%s: guest_invites %v, max_guests %d", name, body.GuestInvites, body.MaxGuests)
		}
	}
}
