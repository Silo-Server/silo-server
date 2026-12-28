package requests

import (
	"errors"
	"strings"
)

var (
	ErrInvalidMediaType = errors.New("invalid media type")
	ErrInvalidInput     = errors.New("invalid request input")
	ErrRequestsDisabled = errors.New("requests are disabled")
	// ErrTitleUnavailable means the metadata service does not know the title
	// or did not answer.
	ErrTitleUnavailable = errors.New("title details are unavailable")
	ErrAlreadyAvailable = errors.New("media is already available")
	ErrAlreadyRequested = errors.New("media is already requested")
	ErrQuotaExceeded    = errors.New("request quota exceeded")
	ErrNotFound         = errors.New("request not found")
	ErrForbidden        = errors.New("request forbidden")
	ErrInvalidState     = errors.New("invalid request state")
	// ErrIntegrationUnreachable reports that the configured request integration
	// (its plugin, or the service behind it) could not be reached. It is a
	// dependency failure, not a bug in the request, so the API layer answers an
	// upstream-unavailable status instead of a generic internal error.
	ErrIntegrationUnreachable = errors.New("request integration is unreachable")
)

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

// IntegrationUnreachableError is a request server the host could not reach,
// with a host-written sentence saying why. It matches
// ErrIntegrationUnreachable. Detail is safe to show an admin; Error also
// carries the underlying cause, for logs only.
type IntegrationUnreachableError struct {
	Detail string
	Err    error
}

func (e *IntegrationUnreachableError) Error() string {
	parts := []string{ErrIntegrationUnreachable.Error()}
	if e.Detail != "" {
		parts = append(parts, e.Detail)
	}
	if e.Err != nil {
		parts = append(parts, e.Err.Error())
	}
	return strings.Join(parts, ": ")
}

func (e *IntegrationUnreachableError) Unwrap() []error {
	if e.Err == nil {
		return []error{ErrIntegrationUnreachable}
	}
	return []error{ErrIntegrationUnreachable, e.Err}
}
