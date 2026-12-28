package apiv2

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/watchtogether"
)

// leaveWatchPartyGuestOperation ends the caller's own seat, and is the one
// guest operation that a seat which has already ended may still call.
const leaveWatchPartyGuestOperation = "leaveWatchPartyGuestSession"

// Rate-limit buckets of the guest operations.
const (
	bucketWatchPartyGuestClaim = "watch_party_guest_claim"
	bucketWatchPartyGuest      = "watch_party_guest"
)

// WatchPartyGuestService is a guest's way into and out of a party.
type WatchPartyGuestService interface {
	LookupWatchPartyGuestInvite(ctx context.Context, token string) (handlers.PartyGuestInviteView, error)
	ClaimWatchPartyGuestInvite(ctx context.Context, token, pass, name string) (watchtogether.GuestPrincipal, error)
	WatchPartyGuestSession(ctx context.Context, p watchtogether.GuestPrincipal) (handlers.PartyGuestSessionView, error)
	LeaveWatchPartyAsGuest(ctx context.Context, p watchtogether.GuestPrincipal) error
	MintWatchPartyGuestSocket(ctx context.Context, p watchtogether.GuestPrincipal) (ticket string, expires time.Time, err error)
	ServeHTTP(http.ResponseWriter, *http.Request)
}

type WatchPartyGuestLookupInput struct {
	Body struct {
		InviteToken string `json:"invite_token" doc:"The token in the invitation's fragment: wpi_ and 43 base64url characters"`
	}
}
type WatchPartyGuestLookupOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         struct {
		HostName   string  `json:"host_name"`
		ServerName string  `json:"server_name"`
		ExpiresAt  Instant `json:"expires_at"`
	}
}
type WatchPartyGuestClaimInput struct {
	Body struct {
		InviteToken string `json:"invite_token" doc:"The token in the invitation's fragment: wpi_ and 43 base64url characters"`
		GuestPass   string `json:"guest_pass" doc:"A secret the client makes for this seat and stores before sending: wpg_ and 32 random bytes as 43 base64url characters. It is the credential of every later request"`
		DisplayName string `json:"display_name" doc:"The name everyone in the party sees, 1 to 40 characters after spaces are trimmed and control characters removed"`
	}
}
type WatchPartyGuestIdentity struct {
	ID          ID     `json:"id"`
	DisplayName string `json:"display_name"`
}
type WatchPartyGuestClaimOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         struct {
		Guest          WatchPartyGuestIdentity `json:"guest"`
		RoomID         ID                      `json:"room_id"`
		SocketProtocol string                  `json:"socket_protocol"`
	}
}

type WatchPartyGuestAudioTrack struct {
	Index    int    `json:"index" doc:"The audio_track_index of a playback start"`
	Language string `json:"language,omitempty" doc:"Language tag (BCP 47)"`
	Label    string `json:"label,omitempty"`
	Codec    string `json:"codec,omitempty"`
	Channels int    `json:"channels,omitempty"`
	Default  bool   `json:"default"`
}
type WatchPartyGuestTitle struct {
	SelectionRevision int64                       `json:"selection_revision"`
	Type              string                      `json:"type"`
	Title             string                      `json:"title"`
	SeriesTitle       string                      `json:"series_title,omitempty"`
	SeasonNumber      int                         `json:"season_number,omitempty"`
	EpisodeNumber     int                         `json:"episode_number,omitempty"`
	Year              int                         `json:"year,omitempty"`
	DurationSeconds   float64                     `json:"duration_seconds"`
	PosterURL         string                      `json:"poster_url,omitempty" format:"uri-reference"`
	PosterThumbhash   string                      `json:"poster_thumbhash,omitempty"`
	BackdropURL       string                      `json:"backdrop_url,omitempty" format:"uri-reference"`
	BackdropThumbhash string                      `json:"backdrop_thumbhash,omitempty"`
	AudioTracks       []WatchPartyGuestAudioTrack `json:"audio_tracks"`
}
type WatchPartyGuestSessionOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         struct {
		Guest WatchPartyGuestIdentity     `json:"guest"`
		Room  watchtogether.GuestSnapshot `json:"room"`
		Title *WatchPartyGuestTitle       `json:"title,omitempty" doc:"What the party plays or plays next. Absent while nothing is selected"`
	}
}
type WatchPartyGuestTicketOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         struct {
		Ticket    string  `json:"ticket"`
		ExpiresAt Instant `json:"expires_at"`
		Protocol  string  `json:"protocol"`
	}
}

func watchPartyGuestIdentityOf(p watchtogether.GuestPrincipal) WatchPartyGuestIdentity {
	return WatchPartyGuestIdentity{ID: ID(p.GuestID), DisplayName: p.DisplayName}
}

func watchPartyGuestTitleOf(t *handlers.PartyGuestTitle) *WatchPartyGuestTitle {
	if t == nil {
		return nil
	}
	out := &WatchPartyGuestTitle{SelectionRevision: t.SelectionRevision, Type: t.Type, Title: t.Title, SeriesTitle: t.SeriesTitle,
		SeasonNumber: t.SeasonNumber, EpisodeNumber: t.EpisodeNumber, Year: t.Year, DurationSeconds: t.DurationSeconds,
		PosterURL: t.PosterURL, PosterThumbhash: t.PosterThumbhash, BackdropURL: t.BackdropURL, BackdropThumbhash: t.BackdropThumbhash,
		AudioTracks: make([]WatchPartyGuestAudioTrack, 0, len(t.AudioTracks))}
	for _, track := range t.AudioTracks {
		out.AudioTracks = append(out.AudioTracks, WatchPartyGuestAudioTrack(track))
	}
	return out
}

func registerWatchPartyGuest(reg *Registry) {
	const root = Prefix + "/watch-party-guest"
	entry := func(path, id, summary, description string, retry RetrySafety) Operation {
		op := Operation{Operation: humaOp(http.MethodPost, root+path, id, "realtime", summary), Class: ClassPublic, ServiceBacked: true, RateLimitBucket: bucketWatchPartyGuestClaim, RetrySafety: retry}
		op.MaxBodyBytes = 1024
		op.Description = description
		op.Errors = []int{http.StatusNotFound}
		return op
	}
	Register(reg, entry("/lookup", "lookupWatchPartyGuestInvite", "Show who invites a guest to a Watch Party, without using the invitation.",
		"404 watch_party_invite_invalid is the one answer for an invitation that is unknown, used, expired or cancelled.", RetrySafetyNaturalIdempotent),
		func(ctx context.Context, in *WatchPartyGuestLookupInput) (*WatchPartyGuestLookupOutput, error) {
			svc := reg.deps.WatchPartyGuest
			if svc == nil {
				return nil, unavailable("watch party guests")
			}
			view, err := svc.LookupWatchPartyGuestInvite(ctx, in.Body.InviteToken)
			if err != nil {
				return nil, watchPartyGuestProblem(err)
			}
			out := &WatchPartyGuestLookupOutput{CacheControl: partyGuestCacheControl}
			out.Body.HostName, out.Body.ServerName, out.Body.ExpiresAt = view.HostName, view.ServerName, NewInstant(view.ExpiresAt)
			return out, nil
		})
	claim := entry("/claim", "claimWatchPartyGuestInvite", "Join a Watch Party as a guest, with the invitation and a pass the client made.",
		"Repeating the request with the same invitation and pass returns the same seat, so a lost answer costs nothing. 409 watch_party_guest_limit: the party is full. "+
			"404 watch_party_invite_invalid is the one answer for an invitation that is unknown, used, expired or cancelled.", RetrySafetyDomainIdentity)
	claim.Errors = append(claim.Errors, http.StatusConflict)
	Register(reg, claim,
		func(ctx context.Context, in *WatchPartyGuestClaimInput) (*WatchPartyGuestClaimOutput, error) {
			svc := reg.deps.WatchPartyGuest
			if svc == nil {
				return nil, unavailable("watch party guests")
			}
			name, ok := handlers.PartyGuestDisplayName(in.Body.DisplayName)
			if !ok {
				return nil, validationProblem("body.display_name", codeInvalid, "Enter a name of 1 to 40 characters.")
			}
			if !watchtogether.ValidGuestPass(in.Body.GuestPass) {
				return nil, invalidGuestPass()
			}
			guest, err := svc.ClaimWatchPartyGuestInvite(ctx, in.Body.InviteToken, in.Body.GuestPass, name)
			if err != nil {
				return nil, watchPartyGuestProblem(err)
			}
			out := &WatchPartyGuestClaimOutput{CacheControl: partyGuestCacheControl}
			out.Body.Guest, out.Body.RoomID, out.Body.SocketProtocol = watchPartyGuestIdentityOf(guest), ID(guest.RoomID), watchtogether.GuestSocketProtocol
			return out, nil
		})

	seated := func(method, path, id, summary string, retry RetrySafety) Operation {
		return Operation{Operation: humaOp(method, root+path, id, "realtime", summary), Class: ClassWatchPartyGuest, ServiceBacked: true, RateLimitBucket: bucketWatchPartyGuest, RetrySafety: retry}
	}
	Register(reg, seated(http.MethodGet, "/session", "getWatchPartyGuestSession", "Read the party and its title as a guest.", ""),
		func(ctx context.Context, _ *struct{}) (*WatchPartyGuestSessionOutput, error) {
			svc, guest, p := reg.partyGuest(ctx)
			if p != nil {
				return nil, p
			}
			view, err := svc.WatchPartyGuestSession(ctx, guest)
			if err != nil {
				return nil, watchPartyGuestProblem(err)
			}
			out := &WatchPartyGuestSessionOutput{CacheControl: partyGuestCacheControl}
			out.Body.Guest, out.Body.Room, out.Body.Title = watchPartyGuestIdentityOf(guest), view.Room, watchPartyGuestTitleOf(view.Title)
			return out, nil
		})
	leave := seated(http.MethodDelete, "/session", leaveWatchPartyGuestOperation, "Leave the party as a guest. A seat that has already ended answers 204.", RetrySafetyNaturalIdempotent)
	leave.DefaultStatus = http.StatusNoContent
	Register(reg, leave, func(ctx context.Context, _ *struct{}) (*struct{}, error) {
		svc, guest, p := reg.partyGuest(ctx)
		if p != nil {
			return nil, p
		}
		if err := svc.LeaveWatchPartyAsGuest(ctx, guest); err != nil {
			return nil, watchPartyGuestProblem(err)
		}
		return &struct{}{}, nil
	})
	Register(reg, seated(http.MethodPost, "/ws-ticket", "createWatchPartyGuestSocketTicket", "Issue a single-use ticket for the guest's room socket.", RetrySafetyNonRetryable),
		func(ctx context.Context, _ *struct{}) (*WatchPartyGuestTicketOutput, error) {
			svc, guest, p := reg.partyGuest(ctx)
			if p != nil {
				return nil, p
			}
			ticket, expires, err := svc.MintWatchPartyGuestSocket(ctx, guest)
			if err != nil {
				return nil, watchPartyGuestProblem(err)
			}
			out := &WatchPartyGuestTicketOutput{CacheControl: partyGuestCacheControl}
			out.Body.Ticket, out.Body.ExpiresAt, out.Body.Protocol = ticket, NewInstant(expires), watchtogether.GuestSocketProtocol
			return out, nil
		})

	responses := socketResponses([]string{"400", "401", "503"}, "Guest handshake refused.", "Guest connection established.", "WebSocket handshake header.")
	raw := Operation{Operation: huma.Operation{Method: http.MethodGet, Path: root + "/ws", OperationID: "watchPartyGuestSocket", Tags: []string{"realtime"}, Summary: "Connect a guest to the party's room using a single-use ticket.", Responses: responses}, Class: ClassPublic, ServiceBacked: true, RateLimitBucket: bucketWatchPartyGuest}
	raw.Parameters = []*huma.Param{
		{Name: eventsProtocolHeader, In: paramInHeader, Required: true, Schema: &huma.Schema{Type: huma.TypeString}, Description: "Offer silo.room.guest.v1 followed by silo.ticket.<single-use-ticket>."},
		{Name: eventsOriginHeader, In: paramInHeader, Schema: &huma.Schema{Type: huma.TypeString}, Description: socketOriginHeaderDoc},
	}
	RegisterRaw(reg, RawOperation{Operation: raw, Protocol: eventsRawProtocol, Reason: "A single-use ticket for one guest's seat and subprotocol checks precede the upgrade; the seat is rechecked and the connection lifetime is bounded."}, socketHandler(reg.deps.WatchPartyGuest, "guest socket unavailable"))
}

// partyGuest returns the guest whose request ctx is.
func (reg *Registry) partyGuest(ctx context.Context) (WatchPartyGuestService, watchtogether.GuestPrincipal, *Problem) {
	guest, ok := apimw.GetPartyGuest(ctx)
	if !ok {
		return nil, guest, NewProblem(TypeAuthenticationRequired, "A guest pass is required.")
	}
	if reg.deps.WatchPartyGuest == nil {
		return nil, guest, unavailable("watch party guests")
	}
	return reg.deps.WatchPartyGuest, guest, nil
}

func invalidGuestPass() *Problem {
	return validationProblem("body.guest_pass", codeInvalid, "Make a new pass and try again.")
}

func watchPartyGuestEnded(reason string) *Problem {
	return NewProblem(TypeWatchPartyGuestEnded, "Your place in this party has ended.").WithReason(reason)
}

func watchPartyGuestProblem(err error) error {
	var ended *watchtogether.GuestEndedError
	switch {
	case errors.Is(err, watchtogether.ErrGuestInviteInvalid):
		return NewProblem(TypeWatchPartyInviteInvalid, "This invitation is no longer valid.")
	case errors.Is(err, watchtogether.ErrGuestLimit):
		return NewProblem(TypeWatchPartyGuestLimit, "This party has reached its guest limit.")
	case errors.Is(err, watchtogether.ErrGuestPassReused):
		return invalidGuestPass()
	case errors.As(err, &ended):
		return watchPartyGuestEnded(ended.Reason)
	case errors.Is(err, watchtogether.ErrRoomClosed), errors.Is(err, watchtogether.ErrRoomNotFound):
		return watchPartyGuestEnded(watchtogether.GuestEndRoomEnded)
	case errors.Is(err, watchtogether.ErrGuestsUnavailable):
		return unavailable("watch party guests")
	default:
		return serviceProblem(err)
	}
}
