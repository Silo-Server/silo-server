package apiv2

import (
	"context"
	"errors"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/playback/remote"
	"github.com/Silo-Server/silo-server/internal/tv"
)

type RemotePlaybackService interface {
	Available(context.Context, remote.Actor) (bool, error)
	Sync(context.Context, remote.Actor, remote.SyncRequest) (remote.Snapshot, error)
	Operate(context.Context, remote.Actor, remote.OperationRequest) (remote.Snapshot, error)
	Respond(context.Context, remote.Actor, remote.ResponseRequest) (remote.Snapshot, error)
}

type RemotePlaybackOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         remote.Snapshot
}

func (reg *Registry) remoteViewer(ctx context.Context) (remote.Actor, *Problem) {
	var actor remote.Actor
	if reg.deps.PlaybackRemote == nil || reg.deps.Playback == nil {
		return actor, NewProblem(TypeCapabilityDisabled, "Remote playback is not enabled.")
	}
	claims := claimsFrom(ctx)
	if !claims.IsOwnLoginSession() || claims.IsGrantedApp() || profileFrom(ctx) == "" || !demoAllows(ctx, reg.deps.DemoSettings) {
		return actor, NewProblem(TypePermissionDenied, "Remote playback requires a signed in device.")
	}
	actor = remote.Actor{UserID: claims.UserID, ProfileID: profileFrom(ctx), LoginID: claims.SessionID}
	ok, err := reg.deps.PlaybackRemote.Available(ctx, actor)
	if err != nil {
		return remote.Actor{}, remoteProblem(err)
	}
	if !ok {
		return remote.Actor{}, NewProblem(TypePermissionDenied, "Remote playback is unavailable for this session.")
	}
	return actor, nil
}

// remoteChannels reports whether the acting profile can use TV channels on its
// devices. A failed read only leaves the feature out of this answer.
func (reg *Registry) remoteChannels(ctx context.Context) bool {
	if reg.deps.TV == nil || reg.deps.TVViewer == nil {
		return false
	}
	capability, err := reg.deps.TV.TVCapability(ctx)
	if err != nil || !capability.Enabled {
		return false
	}
	scope, _ := scopeFrom(ctx)
	profile, err := reg.deps.TV.TVProfileCapability(ctx, scope, capability)
	return err == nil && profile.Allowed
}

// remoteChannel reads the channel a request names as the acting profile sees
// it, before the service locks the roster. An empty id names none.
func (reg *Registry) remoteChannel(ctx context.Context, id string) (*remote.Channel, error) {
	if id == "" {
		return nil, nil
	}
	if reg.deps.TV == nil || reg.deps.TVViewer == nil {
		return nil, remote.ErrChannelNotFound
	}
	if enabled, err := reg.deps.TV.TVEnabled(ctx); err != nil {
		return nil, err
	} else if !enabled {
		return nil, remote.ErrChannelNotFound
	}
	scope, _ := scopeFrom(ctx)
	channel, err := reg.deps.TVViewer.TVChannel(ctx, scope, id)
	if errors.Is(err, tv.ErrNotFound) {
		return nil, remote.ErrChannelNotFound
	}
	if err != nil {
		return nil, err
	}
	return &remote.Channel{ID: channel.ID, Name: channel.Name, Number: channel.Number}, nil
}

func registerRemotePlayback(reg *Registry) {
	sync := func(s RemotePlaybackService, ctx context.Context, a remote.Actor, req remote.SyncRequest) (_ remote.Snapshot, err error) {
		if req.Channel, err = reg.remoteChannel(ctx, req.ChannelID); err != nil {
			return remote.Snapshot{}, err
		}
		return s.Sync(ctx, a, req)
	}
	operate := func(s RemotePlaybackService, ctx context.Context, a remote.Actor, req remote.OperationRequest) (_ remote.Snapshot, err error) {
		if req.Channel, err = reg.remoteChannel(ctx, req.ChannelID); err != nil {
			return remote.Snapshot{}, err
		}
		return s.Operate(ctx, a, req)
	}
	registerRemoteCommand(reg, "sync", "syncRemotePlayback", "Report this device and wait for playback changes on the active profile.", RetrySafetyCoalescing, true, sync)
	registerRemoteCommand(reg, "operations", "requestRemotePlayback", "Move or control playback or manage a saved group. Reuse the operation ID only to replay the same request.", RetrySafetyDomainIdentity, false, operate)
	registerRemoteCommand(reg, "responses", "respondRemotePlayback", "Acknowledge a command delivered to this device. Repeat the same response if delivery is uncertain.", RetrySafetyDomainIdentity, false, RemotePlaybackService.Respond)
}

func registerRemoteCommand[T any](reg *Registry, path, id, summary string, retry RetrySafety, untimed bool, run func(RemotePlaybackService, context.Context, remote.Actor, T) (remote.Snapshot, error)) {
	op := Operation{Operation: humaOp(http.MethodPost, Prefix+"/playback/remote/"+path, id, "playback", summary), Class: ClassProfileScoped, ServiceBacked: true, RetrySafety: retry, DemoRestricted: true, Untimed: untimed}
	op.Errors = []int{http.StatusForbidden, http.StatusNotFound, http.StatusConflict, http.StatusUnprocessableEntity, http.StatusServiceUnavailable}
	Register(reg, withOrigins(op, grantedRefusedOtherDevice), func(ctx context.Context, in *struct{ Body T }) (*RemotePlaybackOutput, error) {
		actor, p := reg.remoteViewer(ctx)
		if p != nil {
			return nil, p
		}
		snap, err := run(reg.deps.PlaybackRemote, ctx, actor, in.Body)
		if err != nil {
			return nil, remoteProblem(err)
		}
		return &RemotePlaybackOutput{CacheControl: playbackCacheControl, Body: snap}, nil
	})
}

func remoteProblem(err error) *Problem {
	switch {
	case errors.Is(err, remote.ErrInvalid):
		return validationProblem("body", "invalid", "Invalid remote playback request.")
	case errors.Is(err, remote.ErrConflict):
		return NewProblem(TypeConflict, "Playback changed. Refresh the device list.")
	case errors.Is(err, remote.ErrForbidden):
		return NewProblem(TypePermissionDenied, "Playback is unavailable for this session.")
	case errors.Is(err, remote.ErrChannelNotFound):
		return NewProblem(TypeNotFound, "TV channel not found.")
	case errors.Is(err, remote.ErrNotFound):
		return NewProblem(TypeNotFound, "The device or command is no longer available.")
	default:
		return NewProblem(TypeDependencyUnavailable, "Remote playback is temporarily unavailable.")
	}
}
