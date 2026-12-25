package apiv2

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/watchtogether"
)

// WatchPartyGuestPlaybackService plays the party's title for a guest.
type WatchPartyGuestPlaybackService interface {
	Capabilities(context.Context, watchtogether.GuestPrincipal) (handlers.PlaybackCapabilitiesView, error)
	Start(context.Context, watchtogether.GuestPrincipal, handlers.PlaybackCaller, int64, playback.StartRequestV3) (playback.DecisionResponseV3, error)
	Replan(context.Context, watchtogether.GuestPrincipal, handlers.PlaybackCaller, string, handlers.PlaybackReplanCommand) (playback.DecisionResponseV3, error)
	Progress(context.Context, watchtogether.GuestPrincipal, handlers.PlaybackCaller, string, handlers.PlaybackProgressCommand) (handlers.PlaybackMutationView, error)
	Stop(context.Context, watchtogether.GuestPrincipal, handlers.PlaybackCaller, string, handlers.PlaybackStopCommand) (handlers.PlaybackMutationView, error)
	RouteEvent(context.Context, watchtogether.GuestPrincipal, handlers.PlaybackCaller, handlers.PlaybackRouteEventCommand) error
}

func registerWatchPartyGuestPlayback(reg *Registry) {}
