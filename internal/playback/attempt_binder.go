package playback

import "context"

// AttemptBinder records the session a start is about to save, and refuses the
// start when it may no longer have one.
type AttemptBinder func(ctx context.Context, sessionID string, effectiveFileID int) error

type attemptBinderKey struct{}

// WithAttemptBinder has a start made with ctx call bind before it saves its
// attempt.
func WithAttemptBinder(ctx context.Context, bind AttemptBinder) context.Context {
	return context.WithValue(ctx, attemptBinderKey{}, bind)
}

// AttemptBinderFrom returns the binder of ctx, or nil when it has none.
func AttemptBinderFrom(ctx context.Context) AttemptBinder {
	bind, _ := ctx.Value(attemptBinderKey{}).(AttemptBinder)
	return bind
}
