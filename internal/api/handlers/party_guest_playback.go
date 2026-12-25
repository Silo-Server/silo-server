package handlers

import (
	"context"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/watchtogether"
)

// PartyGuestPlayback plays the party's current title for a Watch Party guest
// under the host's account.
type PartyGuestPlayback struct {
	playback *PlaybackHandler
	guests   watchtogether.PartyGuestAuthority
	resolver apimw.ViewerResolver
}

func NewPartyGuestPlayback(h *PlaybackHandler, guests watchtogether.PartyGuestAuthority, resolver apimw.ViewerResolver) *PartyGuestPlayback {
	return &PartyGuestPlayback{playback: h, guests: guests, resolver: resolver}
}

func (g *PartyGuestPlayback) Capabilities(ctx context.Context, p watchtogether.GuestPrincipal) (PlaybackCapabilitiesView, error) {
	return PlaybackCapabilitiesView{}, watchtogether.ErrGuestsUnavailable
}

func (g *PartyGuestPlayback) Start(ctx context.Context, p watchtogether.GuestPrincipal, caller PlaybackCaller, revision int64, req playback.StartRequestV3) (playback.DecisionResponseV3, error) {
	return playback.DecisionResponseV3{}, watchtogether.ErrGuestsUnavailable
}

func (g *PartyGuestPlayback) Replan(ctx context.Context, p watchtogether.GuestPrincipal, caller PlaybackCaller, sessionID string, cmd PlaybackReplanCommand) (playback.DecisionResponseV3, error) {
	return playback.DecisionResponseV3{}, watchtogether.ErrGuestsUnavailable
}

func (g *PartyGuestPlayback) Progress(ctx context.Context, p watchtogether.GuestPrincipal, caller PlaybackCaller, sessionID string, cmd PlaybackProgressCommand) (PlaybackMutationView, error) {
	return PlaybackMutationView{}, watchtogether.ErrGuestsUnavailable
}

func (g *PartyGuestPlayback) Stop(ctx context.Context, p watchtogether.GuestPrincipal, caller PlaybackCaller, sessionID string, cmd PlaybackStopCommand) (PlaybackMutationView, error) {
	return PlaybackMutationView{}, watchtogether.ErrGuestsUnavailable
}

func (g *PartyGuestPlayback) RouteEvent(ctx context.Context, p watchtogether.GuestPrincipal, caller PlaybackCaller, cmd PlaybackRouteEventCommand) error {
	return watchtogether.ErrGuestsUnavailable
}

// EndAll ends the guest's open streams now. The sweep ends whatever it leaves.
func (g *PartyGuestPlayback) EndAll(ctx context.Context, guestID string) error { return nil }

// HostScopeForGuest returns ctx with the access of the party's host, which
// decides what a guest may play and see.
func HostScopeForGuest(ctx context.Context, resolver apimw.ViewerResolver, p watchtogether.GuestPrincipal) (context.Context, error) {
	return ctx, watchtogether.ErrGuestsUnavailable
}
