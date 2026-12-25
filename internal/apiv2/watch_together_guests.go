package apiv2

import (
	"context"
	"errors"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/watchtogether"
)

// WatchTogetherGuestService lets a party's host invite and remove guests
// without an account.
type WatchTogetherGuestService interface {
	CreateWatchPartyGuestInvite(ctx context.Context, roomID string, userID int, profileID string, reusable bool) (watchtogether.GuestInvite, error)
	ListWatchPartyGuests(ctx context.Context, roomID string, userID int, profileID string) (guests []watchtogether.GuestView, limit int, err error)
	EndWatchPartyGuest(ctx context.Context, roomID string, userID int, profileID, guestID string) error
	WatchPartyGuestInvitesAvailable(ctx context.Context, userID int) (allowed bool, maxGuests int, err error)
}

// partyGuestCacheControl keeps invitations and what guests read out of caches.
const partyGuestCacheControl = "no-store"

// partyGuestInvitePath opens an invitation in the web app. The token stays in
// the fragment, which browsers do not send.
const partyGuestInvitePath = "/party-guest#"

type WatchTogetherGuest struct {
	ID          ID       `json:"id"`
	State       string   `json:"state" enum:"invited,joined" doc:"invited: a link that still works. joined: a guest"`
	Reusable    bool     `json:"reusable" doc:"Whether the link works for anyone who has it, and not only for one person. false for a guest"`
	DisplayName string   `json:"display_name,omitempty" doc:"The name the guest gave themselves"`
	Connected   bool     `json:"connected" doc:"Whether the guest is in the party now"`
	Watching    bool     `json:"watching" doc:"Whether the guest has a running stream, which counts toward the host's limits"`
	CreatedAt   Instant  `json:"created_at"`
	ExpiresAt   *Instant `json:"expires_at,omitempty" doc:"When the link stops working"`
	JoinedAt    *Instant `json:"joined_at,omitempty"`
}

func watchTogetherGuestOf(v watchtogether.GuestView) WatchTogetherGuest {
	out := WatchTogetherGuest{ID: ID(v.ID), State: v.State, Reusable: v.Reusable, DisplayName: v.DisplayName, Connected: v.Connected, Watching: v.Watching, CreatedAt: NewInstant(v.CreatedAt)}
	if v.State == watchtogether.GuestStateInvited {
		out.ExpiresAt = new(NewInstant(v.ExpiresAt))
	} else {
		out.JoinedAt = new(NewInstant(v.JoinedAt))
	}
	return out
}

type WatchTogetherGuestRoomInput struct {
	RoomID string `path:"room_id"`
}
type WatchTogetherGuestInviteRequest struct {
	Reusable bool `json:"reusable,omitempty" doc:"true: anyone with the link can join until the party is full. false: the link works once"`
}
type WatchTogetherGuestInviteInput struct {
	WatchTogetherGuestRoomInput
	Body *WatchTogetherGuestInviteRequest `required:"false" doc:"Absent makes a link that works once"`
}
type WatchTogetherGuestInput struct {
	RoomID  string `path:"room_id"`
	GuestID string `path:"guest_id"`
}
type WatchTogetherGuestInviteOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         struct {
		Guest      WatchTogetherGuest `json:"guest"`
		InvitePath string             `json:"invite_path" doc:"The invitation, as a path on this server. Shown only here"`
	}
}
type WatchTogetherGuestListOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         struct {
		Items []WatchTogetherGuest `json:"items"`
		Limit int                  `json:"limit" doc:"How many guests and unused links for one person the party may have. A reusable link does not count, the guests who join with it do"`
	}
}

func registerWatchTogetherGuests(reg *Registry) {
	const root = Prefix + "/watch-together/rooms/{room_id}"
	operation := func(method, path, id, summary, description string, status int, retry RetrySafety) Operation {
		op := Operation{Operation: humaOp(method, root+path, id, "realtime", summary), Class: ClassProfileScoped, DemoRestricted: true, ServiceBacked: true, RetrySafety: retry}
		op.DefaultStatus = status
		op.Errors = []int{http.StatusConflict}
		op.Description = description + watchTogetherHostOtherAppRule
		return withOrigins(op, grantedRefusedRoomHost)
	}

	Register(reg, operation(http.MethodPost, "/guest-invites", "createWatchTogetherGuestInvite",
		"Create a link that lets people without an account watch this party.",
		"The link works once, or for anyone who has it when reusable, and expires after 24 hours. A party has one reusable link: a new one cancels the earlier one, whose guests stay. Repeating the request makes another link; list the guests to find and cancel one whose answer was lost. "+
			"409 capability_disabled: the server does not allow guests. 403 not_permitted: this account may not invite them. "+
			"409 watch_party_guest_limit: the party has its most guests and unused links for one person. ",
		http.StatusCreated, RetrySafetyNonRetryable),
		func(ctx context.Context, in *WatchTogetherGuestInviteInput) (*WatchTogetherGuestInviteOutput, error) {
			svc, user, profile, p := reg.guestHost(ctx)
			if p != nil {
				return nil, p
			}
			invite, err := svc.CreateWatchPartyGuestInvite(ctx, in.RoomID, user, profile, in.Body != nil && in.Body.Reusable)
			if err != nil {
				return nil, watchTogetherGuestProblem(err)
			}
			out := &WatchTogetherGuestInviteOutput{CacheControl: partyGuestCacheControl}
			out.Body.Guest = watchTogetherGuestOf(invite.Guest)
			out.Body.InvitePath = partyGuestInvitePath + invite.Token
			return out, nil
		})

	list := operation(http.MethodGet, "/guests", "listWatchTogetherGuests",
		"List the party's guests and working guest links as its host, oldest first.", "", http.StatusOK, "")
	list.DemoRestricted = false
	Register(reg, list, func(ctx context.Context, in *WatchTogetherGuestRoomInput) (*WatchTogetherGuestListOutput, error) {
		svc, user, profile, p := reg.guestHost(ctx)
		if p != nil {
			return nil, p
		}
		guests, limit, err := svc.ListWatchPartyGuests(ctx, in.RoomID, user, profile)
		if err != nil {
			return nil, watchTogetherGuestProblem(err)
		}
		out := &WatchTogetherGuestListOutput{CacheControl: partyGuestCacheControl}
		out.Body.Limit = limit
		out.Body.Items = make([]WatchTogetherGuest, 0, len(guests))
		for _, guest := range guests {
			out.Body.Items = append(out.Body.Items, watchTogetherGuestOf(guest))
		}
		return out, nil
	})

	Register(reg, operation(http.MethodDelete, "/guests/{guest_id}", "endWatchTogetherGuest",
		"Cancel a guest link or remove a guest from the party.",
		"Guests who joined with a cancelled link stay. A removed guest's stream ends and their link stops working, for everyone if it is reusable. One that has already ended answers 204. ",
		http.StatusNoContent, RetrySafetyNaturalIdempotent),
		func(ctx context.Context, in *WatchTogetherGuestInput) (*struct{}, error) {
			svc, user, profile, p := reg.guestHost(ctx)
			if p != nil {
				return nil, p
			}
			if err := svc.EndWatchPartyGuest(ctx, in.RoomID, user, profile, in.GuestID); err != nil {
				return nil, watchTogetherGuestProblem(err)
			}
			return &struct{}{}, nil
		})
}

func (reg *Registry) guestHost(ctx context.Context) (WatchTogetherGuestService, int, string, *Problem) {
	if reg.deps.WatchTogetherGuests == nil {
		return nil, 0, "", unavailable("watch party guests")
	}
	user, profile, p := viewerIdentity(ctx)
	return reg.deps.WatchTogetherGuests, user, profile, p
}

func watchTogetherGuestProblem(err error) error {
	switch {
	case errors.Is(err, watchtogether.ErrRoomForbidden):
		return NewProblem(TypePermissionDenied, "Only the host account and profile may manage this room's guests.")
	case errors.Is(err, watchtogether.ErrGuestsDisabled):
		return NewProblem(TypeCapabilityDisabled, "This server does not allow Watch Party guests.")
	case errors.Is(err, watchtogether.ErrGuestsNotAllowed):
		return NewProblem(TypeNotPermitted, "This account may not invite Watch Party guests.")
	case errors.Is(err, watchtogether.ErrGuestLimit):
		return NewProblem(TypeWatchPartyGuestLimit, "This party has reached its guest limit.")
	case errors.Is(err, watchtogether.ErrGuestNotFound):
		return NewProblem(TypeNotFound, "The guest was not found.")
	case errors.Is(err, watchtogether.ErrGuestsUnavailable):
		return unavailable("watch party guests")
	default:
		return suggestionProblem(err)
	}
}

// watchPartyGuestInvites reports whether the caller may invite guests to the
// parties it hosts, and how many per party.
func (reg *Registry) watchPartyGuestInvites(ctx context.Context) (bool, int, error) {
	claims := claimsFrom(ctx)
	if reg.deps.WatchTogetherGuests == nil || claims == nil || !demoAllows(ctx, reg.deps.DemoSettings) {
		return false, 0, nil
	}
	return reg.deps.WatchTogetherGuests.WatchPartyGuestInvitesAvailable(ctx, claims.UserID)
}
