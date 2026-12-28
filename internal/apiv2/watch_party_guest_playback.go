package apiv2

import (
	"context"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/watchtogether"
)

const (
	opGetWatchPartyGuestPlaybackCapabilities = "getWatchPartyGuestPlaybackCapabilities"
	opStartWatchPartyGuestPlayback           = "startWatchPartyGuestPlayback"
	opReplanWatchPartyGuestPlayback          = "replanWatchPartyGuestPlayback"
	opReportWatchPartyGuestProgress          = "reportWatchPartyGuestProgress"
	opStopWatchPartyGuestPlayback            = "stopWatchPartyGuestPlayback"
	opReportWatchPartyGuestRouteEvent        = "reportWatchPartyGuestRouteEvent"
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

// PartyGuestStartBody is a start without a file or a profile: the party decides
// both.
type PartyGuestStartBody struct {
	PlaybackStartOptions
	SelectionRevision int64 `json:"selection_revision" minimum:"0" doc:"The selection_revision of the party the client is showing. A party that has moved on answers 409 watch_party_guest_not_ready."`
}
type PartyGuestStartInput struct {
	PlaybackRequestHeaders
	PlaybackDeviceHeaders
	Body PartyGuestStartBody
}

func registerWatchPartyGuestPlayback(reg *Registry) {
	op := func(method, path, id, summary string, errors ...int) Operation {
		operation := Operation{
			Operation:       humaOp(method, Prefix+"/watch-party-guest/playback"+path, id, "watch-party-guest", summary),
			Class:           ClassWatchPartyGuest,
			RateLimitBucket: bucketWatchPartyGuest,
			ServiceBacked:   true,
		}
		if method != http.MethodGet {
			operation.RetrySafety = RetrySafetyDomainIdentity
			operation.Errors = append([]int{http.StatusUnprocessableEntity, http.StatusServiceUnavailable}, errors...)
		}
		return operation
	}

	Register(reg, op(http.MethodGet, "/capabilities", opGetWatchPartyGuestPlaybackCapabilities,
		"Discover the playback installation, protocol versions, features and deliveries this server offers a Watch Party guest."),
		func(ctx context.Context, _ *CapabilityInput) (*PlaybackCapabilitiesOutput, error) {
			service, guest, p := reg.partyGuestPlayback(ctx)
			if p != nil {
				return nil, p
			}
			view, err := service.Capabilities(ctx, guest)
			if err != nil {
				return nil, playbackProblem(err)
			}
			return &PlaybackCapabilitiesOutput{CacheControl: playbackCacheControl, Body: PlaybackCapabilities{
				InstallationID:   ID(view.InstallationID),
				Capability:       Capability{State: view.State, Allowed: new(view.Allowed)},
				ProtocolVersions: view.ProtocolVersions,
				Features:         view.Features,
				Deliveries:       view.Deliveries,
			}}, nil
		})

	start := op(http.MethodPost, "/start", opStartWatchPartyGuestPlayback,
		"Start the title the party is playing, at the party's position. The request describes the player; the party decides the file, the position and automatic quality, and nothing is saved to anyone's watch history. origin, start_position, quality_preference, allow_alternate_versions, progress_persistence and media_transport are validated as for an account and otherwise ignored. Replaying the same attempt id with the same request returns the stored decision. The stream counts against the host's limits.",
		http.StatusConflict, http.StatusGone)
	start.DefaultStatus = http.StatusCreated
	Register(reg, start, func(ctx context.Context, in *PartyGuestStartInput) (*PlaybackStartOutput, error) {
		if in.Body.BandwidthEstimateSource != "" && in.Body.BandwidthEstimateKbps == nil {
			return nil, NewProblem(TypeMalformedRequest, "bandwidth_estimate_source requires bandwidth_estimate_kbps")
		}
		service, guest, caller, p := reg.partyGuestCaller(ctx, in.PlaybackRequestHeaders, in.Body.InstallationID)
		if p != nil {
			return nil, p
		}
		request := in.Body.domain()
		// The party supplies the file and the profile. Placeholders let the
		// rest be judged before a start is reserved, which ends the guest's
		// current stream. Track IDs name their file, so they supply it here.
		checked := request
		checked.FileID, checked.ProfileID = 1, guest.ProfileID()
		for _, track := range []string{request.AudioTrackID, request.SubtitleTrackID} {
			if file, _, _, ok := playback.ParseTrackIDV3(track); ok {
				checked.FileID = file
				break
			}
		}
		if p := validatePlaybackStart(checked); p != nil {
			return nil, p
		}
		caller.DeclaredDevice = handlers.NewDeviceMetadata(in.SiloDeviceID, in.SiloDeviceName, in.SiloDevicePlatform)
		response, err := service.Start(ctx, guest, caller, in.Body.SelectionRevision, request)
		if err != nil {
			return nil, playbackProblem(err)
		}
		return &PlaybackStartOutput{Body: playbackDecision(response)}, nil
	})

	Register(reg, op(http.MethodPost, "/{session_id}/replan", opReplanWatchPartyGuestPlayback,
		"Replan the guest's stream after a route failure, a seek to the party's position, or a track, bandwidth or output change. Quality stays automatic. The reply is a whole replacement plan.",
		http.StatusNotFound, http.StatusConflict, http.StatusGone),
		func(ctx context.Context, in *PlaybackReplanInput) (*PlaybackReplanOutput, error) {
			service, guest, caller, p := reg.partyGuestCaller(ctx, in.PlaybackRequestHeaders, in.Body.InstallationID)
			if p != nil {
				return nil, p
			}
			command, p := in.Body.command()
			if p != nil {
				return nil, p
			}
			response, err := service.Replan(ctx, guest, caller, string(in.SessionID), command)
			if err != nil {
				return nil, playbackProblem(err)
			}
			return &PlaybackReplanOutput{Body: playbackDecision(response)}, nil
		})

	Register(reg, op(http.MethodPost, "/{session_id}/progress", opReportWatchPartyGuestProgress,
		"Report a sequenced progress sample of the guest's stream. It keeps the stream alive and is not saved as anyone's progress.",
		http.StatusConflict, http.StatusGone),
		func(ctx context.Context, in *PlaybackProgressInput) (*PlaybackMutationOutput, error) {
			service, guest, caller, p := reg.partyGuestCaller(ctx, in.PlaybackRequestHeaders, in.Body.InstallationID)
			if p != nil {
				return nil, p
			}
			view, err := service.Progress(ctx, guest, caller, string(in.SessionID), handlers.PlaybackProgressCommand{Sequence: in.Body.Sequence, Position: in.Body.Position, IsPaused: in.Body.IsPaused})
			return playbackMutation(ctx, in.SessionID, view, err)
		})

	Register(reg, op(http.MethodDelete, "/{session_id}", opStopWatchPartyGuestPlayback,
		"Stop the guest's stream with a client-minted stop id. The guest stays in the party.", http.StatusConflict),
		func(ctx context.Context, in *PlaybackStopInput) (*PlaybackMutationOutput, error) {
			service, guest, caller, p := reg.partyGuestCaller(ctx, in.PlaybackRequestHeaders, in.Body.InstallationID)
			if p != nil {
				return nil, p
			}
			command, p := in.Body.command()
			if p != nil {
				return nil, p
			}
			view, err := service.Stop(ctx, guest, caller, string(in.SessionID), command)
			return playbackMutation(ctx, in.SessionID, view, err)
		})

	event := op(http.MethodPost, "/route-events", opReportWatchPartyGuestRouteEvent,
		"Record one playback route diagnostic for an attempt of this guest. Never retried automatically; a 429 means drop the event.",
		http.StatusForbidden, http.StatusTooManyRequests)
	event.RetrySafety = RetrySafetyNonRetryable
	event.DefaultStatus = http.StatusAccepted
	Register(reg, event, func(ctx context.Context, in *PlaybackRouteEventInput) (*PlaybackRouteEventOutput, error) {
		service, guest, caller, p := reg.partyGuestCaller(ctx, in.PlaybackRequestHeaders, in.Body.InstallationID)
		if p != nil {
			return nil, p
		}
		command, p := in.Body.command()
		if p != nil {
			return nil, p
		}
		if err := service.RouteEvent(ctx, guest, caller, command); err != nil {
			return nil, playbackProblem(err)
		}
		return &PlaybackRouteEventOutput{Status: http.StatusAccepted, Body: PlaybackRouteEventReceipt{EventID: in.Body.EventID, Outcome: adminHistoryAccepted}}, nil
	})
}

func (reg *Registry) partyGuestPlayback(ctx context.Context) (WatchPartyGuestPlaybackService, watchtogether.GuestPrincipal, *Problem) {
	guest, ok := apimw.GetPartyGuest(ctx)
	if !ok {
		return nil, guest, NewProblem(TypeAuthenticationRequired, "A guest pass is required.")
	}
	if reg.deps.WatchPartyGuestPlayback == nil {
		return nil, guest, NewProblem(TypeDependencyUnavailable, "Watch Party guest playback is not available on this server.")
	}
	return reg.deps.WatchPartyGuestPlayback, guest, nil
}

func (reg *Registry) partyGuestCaller(ctx context.Context, headers PlaybackRequestHeaders, installation ID) (WatchPartyGuestPlaybackService, watchtogether.GuestPrincipal, handlers.PlaybackCaller, *Problem) {
	service, guest, p := reg.partyGuestPlayback(ctx)
	if p != nil {
		return nil, guest, handlers.PlaybackCaller{}, p
	}
	caller, p := playbackClient(ctx, headers, installation)
	return service, guest, caller, p
}
