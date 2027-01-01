package apiv2

import (
	"context"
	"errors"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/playback/remote"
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

func registerRemotePlayback(reg *Registry) {
	registerRemoteCommand(reg, "sync", "syncRemotePlayback", "Report this device and wait for playback changes on the active profile.", RetrySafetyCoalescing, true, RemotePlaybackService.Sync)
	registerRemoteCommand(reg, "operations", "requestRemotePlayback", "Move or control playback or manage a saved group. Reuse the operation ID only to replay the same request.", RetrySafetyDomainIdentity, false, RemotePlaybackService.Operate)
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
	case errors.Is(err, remote.ErrNotFound):
		return NewProblem(TypeNotFound, "The device or command is no longer available.")
	default:
		return NewProblem(TypeDependencyUnavailable, "Remote playback is temporarily unavailable.")
	}
}
