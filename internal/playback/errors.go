package playback

import (
	"errors"
	"fmt"
)

// Sentinel errors for playback operations.
var (
	ErrSessionNotFound          = errors.New("playback session not found")
	ErrTooManyStreams           = errors.New("too many concurrent streams")
	ErrTooManyTranscodes        = errors.New("too many concurrent transcodes")
	ErrTranscodingDisabled      = errors.New("transcoding is disabled for this user")
	ErrAudioTranscodingDisabled = errors.New("audio transcoding is disabled for this user")
	// ErrPlaybackNotAllowed is the generic policy admission denial: a denial
	// without a recognized concurrency-limit code (e.g. an admin custom
	// override, or a failed policy evaluation) must not masquerade as one.
	ErrPlaybackNotAllowed = errors.New("playback not allowed by policy")
	ErrFileNotFound       = errors.New("media file not found")
	ErrTranscodeFailed    = errors.New("transcode process failed")
	ErrSegmentNotFound    = errors.New("segment not found")
	ErrManifestNotReady   = errors.New("manifest not ready")
	// ErrPastEndOfStream reports a video segment after the media's last one,
	// which the session learns when an FFmpeg reads its input to the end. No
	// generation writes it. It wraps ErrSegmentNotFound, so a caller that does
	// not answer it (TranscodeSession.ServePastEndOfStream) still answers not
	// found.
	ErrPastEndOfStream = fmt.Errorf("past the end of the stream: %w", ErrSegmentNotFound)
	// ErrManifestQueryTooLong rejects a playlist request whose query is longer
	// than maxManifestQueryBytes, or would make the playlist larger than
	// maxManifestBytes. Retrying the request or moving the transcode cannot
	// help: answer a 400.
	ErrManifestQueryTooLong = errors.New("playlist request query too long")
	// ErrToneMapSourceValidationUnavailable reports that the executor could not
	// freshly probe the source metadata needed to validate a tone-map recipe.
	// The failure is transient: callers may retry after the source or probe
	// executable becomes available again.
	ErrToneMapSourceValidationUnavailable = errors.New("tone-map source validation unavailable")
	// ErrToneMapExecutorUnavailable reports a transient failure while probing the
	// executor needed by an otherwise valid frozen tone-map recipe. Unsupported
	// executors remain ordinary validation errors and are not retry-classified.
	ErrToneMapExecutorUnavailable = errors.New("tone-map executor unavailable")
	// ErrSessionSuperseded means the session a restart was about to re-spawn is
	// no longer the live mapped session (a concurrent teardown or reconstruct
	// replaced it while the restart waited for the per-session lifecycle lock).
	// The caller must not re-spawn ffmpeg for the stale handle.
	ErrSessionSuperseded = errors.New("transcode session superseded")
	// ErrLimitProviderUnavailable wraps a failure to load a user's admission
	// limits from the limit provider (e.g. a transient Postgres error during a
	// post-restart reconstruct wave). It is distinct from the genuine over-cap
	// sentinels (ErrTooManyStreams / ErrTooManyTranscodes): a provider failure
	// means limits could not be evaluated at all, so callers may choose to fail
	// open rather than treat the session as over its (unknown) cap.
	ErrLimitProviderUnavailable = errors.New("session limit provider unavailable")
)
