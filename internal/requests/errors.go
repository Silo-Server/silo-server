package requests

import "errors"

var (
	ErrInvalidMediaType = errors.New("invalid media type")
	ErrInvalidInput     = errors.New("invalid request input")
	ErrRequestsDisabled = errors.New("requests are disabled")
	ErrUserBlocked      = errors.New("user is blocked from requesting")
	ErrQuotaExceeded    = errors.New("request quota exceeded")
	ErrAlreadyAvailable = errors.New("media is already available")
	ErrAlreadyRequested = errors.New("media is already requested")
	// ErrNotRequested answers a follow for a title nobody has an active
	// request for; the viewer should request it instead.
	ErrNotRequested = errors.New("media has no active request")
	ErrNotFound     = errors.New("request not found")
	ErrForbidden    = errors.New("request forbidden")
	ErrInvalidState = errors.New("invalid request state")
	// ErrIntegrationUnreachable reports that the configured request integration
	// (its plugin, or the service behind it) could not be reached. It is a
	// dependency failure, not a bug in the request, so the API layer answers an
	// upstream-unavailable status instead of a generic internal error.
	ErrIntegrationUnreachable = errors.New("request integration is unreachable")
	// ErrTMDBUnavailable reports that TMDB failed to answer for a read that
	// cannot be served without it, so the API layer answers a retryable
	// dependency failure rather than an empty result or an internal error.
	ErrTMDBUnavailable = errors.New("tmdb is unavailable")
)

type QuotaError struct {
	Used       int
	Limit      int
	WindowDays int
}

func (e QuotaError) Error() string {
	return ErrQuotaExceeded.Error()
}

func (e QuotaError) Unwrap() error {
	return ErrQuotaExceeded
}

// ValidationError carries plugin Validate results back to the API layer.
type ValidationError struct {
	FieldErrors map[string]string
	FormError   string
}

func (e *ValidationError) Error() string {
	if e.FormError != "" {
		return e.FormError
	}
	return "validation failed"
}

// InvalidStateError is ErrInvalidState with a sentence for the admin on what
// blocks the action and how to unblock it; the API layer sends it as the
// conflict's detail.
type InvalidStateError struct {
	Detail string
}

func (e *InvalidStateError) Error() string { return e.Detail }

func (e *InvalidStateError) Unwrap() error { return ErrInvalidState }
