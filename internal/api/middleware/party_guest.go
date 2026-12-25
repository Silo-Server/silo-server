package middleware

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/watchtogether"
)

// CodePartyGuestEnded is the error code of a request with the pass of a Watch
// Party guest whose seat has ended. The gate records the seat's end reason as
// the denial reason.
const CodePartyGuestEnded = "watch_party_guest_ended"

type partyGuestKey struct{}

// SetPartyGuest marks ctx as a Watch Party guest's request.
func SetPartyGuest(ctx context.Context, p watchtogether.GuestPrincipal) context.Context {
	return context.WithValue(ctx, partyGuestKey{}, p)
}

// GetPartyGuest returns the guest whose request ctx is. Such a request has no
// account, profile, claims or access scope.
func GetPartyGuest(ctx context.Context) (watchtogether.GuestPrincipal, bool) {
	p, ok := ctx.Value(partyGuestKey{}).(watchtogether.GuestPrincipal)
	return p, ok
}

// PartyGuestAuthenticator resolves a guest's pass to a live seat.
type PartyGuestAuthenticator interface {
	AuthenticateGuest(ctx context.Context, pass string) (watchtogether.GuestPrincipal, error)
}

// PartyGuestAuth admits Watch Party guests by their pass.
type PartyGuestAuth struct{ guests PartyGuestAuthenticator }

func NewPartyGuestAuth(guests PartyGuestAuthenticator) *PartyGuestAuth {
	return &PartyGuestAuth{guests: guests}
}

// Require admits a request whose Authorization header carries the pass of a
// live seat. It reads no other credential: a pass in a URL would leak, and an
// account's token names no seat.
func (a *PartyGuestAuth) Require(next http.Handler) http.Handler { return a.require(next, false) }

// RequireEvenEnded also admits the pass of a seat that has ended, for the
// request that ends it.
func (a *PartyGuestAuth) RequireEvenEnded(next http.Handler) http.Handler {
	return a.require(next, true)
}

func (a *PartyGuestAuth) require(next http.Handler, evenEnded bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pass, ok := parseBearerHeader(r.Header.Get("Authorization"))
		if !ok {
			writeUnauthorized(w, "A guest pass is required", "")
			return
		}
		guest, err := a.guests.AuthenticateGuest(r.Context(), pass)
		var ended *watchtogether.GuestEndedError
		switch {
		case err == nil:
		case errors.Is(err, watchtogether.ErrGuestUnknown):
			writeUnauthorized(w, "Invalid guest pass", ReasonInvalidCredential)
			return
		case errors.As(err, &ended):
			if !evenEnded {
				recordDenialReason(w, ended.Reason)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusGone)
				_ = json.NewEncoder(w).Encode(errorResponse{Error: CodePartyGuestEnded, Message: "This guest's place in the party has ended"})
				return
			}
			guest = ended.Guest
		default:
			writeCredentialCheckUnavailable(w, r, err)
			return
		}
		next.ServeHTTP(w, r.WithContext(SetPartyGuest(r.Context(), guest)))
	})
}
