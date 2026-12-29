package livetv

import (
	"errors"
	"fmt"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// Errors the boundaries answer. Each is matched with errors.Is; none carries
// an address, a header or a response body.
var (
	// ErrNotFound is a source, channel, session, ingest or guide source that
	// does not exist, or that the caller may not see: the two are not told
	// apart. It, ErrInvalid and ErrStale are the lineup's own errors, so a
	// caller of either package matches one set.
	ErrNotFound = tv.ErrNotFound
	// ErrInvalid is input that cannot be stored or acted on. A *FieldError
	// names the member.
	ErrInvalid = tv.ErrInvalidInput
	// ErrStale is a write at a revision the row no longer has.
	ErrStale = tv.ErrStaleRevision
	// ErrNotAvailable means the part of the live core asked for is not in
	// this build or is turned off. The API answers 501 for it.
	ErrNotAvailable = errors.New("livetv: not available")
	// ErrServerStopping distinguishes a tune interrupted by shutdown
	// from a playback failure so clients can retry on another server.
	ErrServerStopping = fmt.Errorf("%w: server stopping", ErrNotAvailable)
	// ErrSessionEnded is a session that expired, was stopped, was replaced,
	// or whose viewer lost access. The API answers 410.
	ErrSessionEnded = errors.New("livetv: session ended")
	// ErrIngestEnded is a fetch that names an ingest its owner no longer
	// holds. The API answers 410; the client asks for a new session.
	ErrIngestEnded = errors.New("livetv: ingest ended")
	// ErrEpochRetired is a playlist or segment of an epoch the packager has
	// left. The API answers 410; the client reloads the master playlist.
	ErrEpochRetired = errors.New("livetv: epoch retired")
	// ErrOutputStarting is a channel that runs, and whose output for this
	// session does not have a rendition yet: the player asks again.
	ErrOutputStarting = errors.New("livetv: the session's output is starting")
	// ErrTooLargeToConvert is video this server cannot convert in time, and a
	// player that takes it as it is can still play. It is ErrUnsupportedSource
	// for the viewer, and never marks the channel.
	ErrTooLargeToConvert = fmt.Errorf("%w: too large to convert on this server", ErrUnsupportedSource)
	// ErrConversionTooSlow is a conversion that ran and could not keep up with
	// its channel. The hub plans a smaller picture (Planner.TooSlow), and rests
	// the conversion when there is none (RestTooSlow). It may work once the server
	// has less to do, so it is no ErrUnsupportedSource, and marks nothing.
	ErrConversionTooSlow = errors.New("livetv: the server cannot convert the channel as fast as it comes")
	// ErrConversionMadeRoom is a conversion that was ended for one that began
	// before it and had become too slow. It is ErrConversionTooSlow, but is not
	// planned again at once: the other is to have its processor time.
	ErrConversionMadeRoom = fmt.Errorf("%w, and it made room for an earlier one", ErrConversionTooSlow)
	// ErrUnsupportedSource is a channel the server has read and cannot
	// package: AC-4, encryption it cannot read, fragmented MP4. Permanent:
	// the channel is marked (Playability).
	ErrUnsupportedSource = errors.New("livetv: unsupported source")
	// ErrUpstreamDenied is a source that refused the request (401, 403) or an
	// address the outbound guard refuses. Permanent: it is not redialed.
	ErrUpstreamDenied = errors.New("livetv: upstream denied")
	// ErrUpstreamUnavailable is a source that could not be reached or whose
	// stream never became valid within the redial budget.
	ErrUpstreamUnavailable = errors.New("livetv: upstream unavailable")
	// ErrStreamUnreadable is an answer that cannot be played and says nothing
	// lasting of the channel: a finished clip in its place, a broken
	// playlist, a stream without a program. The channel rests like one whose
	// packager failed, and is not marked. It is ErrUpstreamUnavailable too.
	ErrStreamUnreadable = fmt.Errorf("%w: the source sent nothing that can be played", ErrUpstreamUnavailable)
	// ErrRepeatingClip says why a start or a stream failed (its packager
	// restarted too often, or its start timed out) when its source looked
	// to be sending a short clip played in a loop instead of the channel:
	// what a provider or a box in between often sends an account that has
	// expired or is at its connection limit. Nothing is ended for looking
	// like a loop alone. It is ErrUpstreamUnavailable too, so a caller that
	// knows nothing more answers it as such.
	ErrRepeatingClip = fmt.Errorf("%w: the source is sending a repeating clip", ErrUpstreamUnavailable)
	// ErrStreamStopped refuses the viewers waiting on a start an
	// administrator stopped (StreamAdmin.StopStream). The API answers 409
	// tv_stream_stopped; a new start is a viewer's to make by hand.
	ErrStreamStopped = errors.New("livetv: an administrator stopped the stream")
	// ErrNotAllowed is a start the server's playback policy denies, as it
	// denies a library title, or could not decide. The API answers 403; a
	// player does not try again by itself.
	ErrNotAllowed = errors.New("livetv: playback denied by policy")
	// ErrCoordination means the shared state that counts limits across
	// servers could not be read. A claim is refused, never made locally.
	ErrCoordination = errors.New("livetv: coordination unavailable")
	// ErrOwnerUnreachable means another server owns the channel's ingest and
	// could not be reached.
	ErrOwnerUnreachable = errors.New("livetv: ingest owner unreachable")
	// ErrAttemptReused is a session request whose attempt id was already
	// used by the same player for another channel or another replaced
	// session. The API answers 409 idempotency_conflict.
	ErrAttemptReused = errors.New("livetv: attempt id reused for another request")
	// ErrCheckUnavailable is a fetch whose access check could not be read.
	// It says nothing of the session, which goes on: delivery answers 503
	// with Retry-After and the player asks again.
	ErrCheckUnavailable = errors.New("livetv: access check unavailable")
	// ErrStreamChanged ends a rendition whose stream changed into one its
	// plan no longer fits (a copied stream that became interlaced, another
	// codec). The stream may well be playable: the hub plans again.
	ErrStreamChanged = errors.New("livetv: stream changed beyond its plan")
	// ErrPackagerFailed ends a rendition whose packager kept failing and
	// used up its restarts.
	ErrPackagerFailed = errors.New("livetv: packager failed")
	// ErrScratchFull ends a rendition, or refuses to start one, because
	// live segments have no room left under the scratch budget.
	ErrScratchFull = errors.New("livetv: scratch space is full")
	// ErrLimitReached is a source or a guide source that cannot be created
	// because the server holds as many as it is set to. What refuses is a
	// *SourceLimitError.
	ErrLimitReached = errors.New("livetv: the server holds as many as it allows")
	// ErrDeviceInUse is a tuner source for a device another source already
	// names. The API answers 409 conflict.
	ErrDeviceInUse = errors.New("livetv: another source is this tuner device")
	// ErrInstallationChanged is a session request from an installation other
	// than the one the login session belongs to.
	ErrInstallationChanged = errors.New("livetv: installation changed")
)

// SourceLimitError is ErrLimitReached with which limit refused and what it is.
// The API answers 409 conflict, naming both.
type SourceLimitError struct {
	// Guide is a limit on guide sources (tv.Settings.MaxGuideSources); without
	// it, on live sources (tv.Settings.MaxLiveSources).
	Guide bool
	Limit int
}

func (e *SourceLimitError) Error() string {
	return fmt.Sprintf("%v: %d", ErrLimitReached, e.Limit)
}

func (e *SourceLimitError) Is(target error) bool { return target == ErrLimitReached }

// LimitScope says which limit refused a viewer.
type LimitScope string

const (
	// LimitSource: the source's connection limit, or a tuner's tuner count,
	// another application's use of the tuners included.
	LimitSource LimitScope = "source"
	// LimitServer: server playback policy or unavailable server capacity.
	LimitServer LimitScope = "server"
	// LimitAccount: the account's stream limit.
	LimitAccount LimitScope = "account"
	// LimitConversionOff: the channel's video must be converted, which this
	// account or this server may not do. No stream coming free changes it.
	LimitConversionOff LimitScope = "conversion_off"
	// LimitConversions: the account or the server converts as many streams
	// as it may.
	LimitConversions LimitScope = "conversion_limit"
)

// LimitError refuses a viewer because a limit is full. It is decided before
// any connection is opened. The API answers 409 tv_stream_limit_reached.
type LimitError struct {
	Scope LimitScope
}

func (e *LimitError) Error() string { return "livetv: stream limit reached: " + string(e.Scope) }

// NotGivenHEVCError is a refused conversion of a channel whose H.265 is copied
// for players that take it, with why this player was not given that copy
// (ReasonNotGivenHEVC's value).
type NotGivenHEVCError struct {
	Err error
	Why string
}

func (e *NotGivenHEVCError) Error() string {
	return e.Err.Error() + " (H.265 not given: " + e.Why + ")"
}
func (e *NotGivenHEVCError) Unwrap() error { return e.Err }

// ConversionRefused reports whether err refuses to convert a channel's video.
func ConversionRefused(err error) bool {
	if limit, ok := errors.AsType[*LimitError](err); ok {
		return limit.Scope == LimitConversionOff || limit.Scope == LimitConversions
	}
	return errors.Is(err, ErrTooLargeToConvert) || errors.Is(err, ErrConversionTooSlow)
}

// FieldError names the member of a request that is refused. Field is spelled
// as the admin routes spell it; Detail names no value.
type FieldError = tv.FieldError
