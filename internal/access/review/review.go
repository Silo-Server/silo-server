// Package review lets a write that is not about live TV, deleting an access
// group, moving an account or changing a profile's limits, be reviewed for
// what it does to live TV access, in the write's own transaction. The stores
// that make such writes don't know who reviews them: a caller that wants a
// review puts a Guard on the context.
package review

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// Guard reviews a write.
type Guard interface {
	// Lock makes reviewed writes run one after the other. A transaction
	// takes it before any other lock, so that two cannot wait for each other.
	Lock(ctx context.Context, tx pgx.Tx) error
	// Run runs write in tx and fails when its result was not reviewed. The
	// caller then rolls tx back.
	Run(ctx context.Context, tx pgx.Tx, write func() error) error
	// RunSourceDelete is Run for a write that deletes a TV source and nothing
	// else, which is judged before it runs.
	RunSourceDelete(ctx context.Context, tx pgx.Tx, sourceID string, write func() error) error
}

type contextKey struct{}

// WithGuard is ctx for a write that guard reviews.
func WithGuard(ctx context.Context, guard Guard) context.Context {
	return context.WithValue(ctx, contextKey{}, guard)
}

// Lock is the context's guard's, or nothing.
func Lock(ctx context.Context, tx pgx.Tx) error {
	if guard, ok := ctx.Value(contextKey{}).(Guard); ok {
		return guard.Lock(ctx, tx)
	}
	return nil
}

// RunSourceDelete is the context's guard's, or write alone.
func RunSourceDelete(ctx context.Context, tx pgx.Tx, sourceID string, write func() error) error {
	if guard, ok := ctx.Value(contextKey{}).(Guard); ok {
		return guard.RunSourceDelete(ctx, tx, sourceID, write)
	}
	return write()
}

// Run is the context's guard's, or write alone.
func Run(ctx context.Context, tx pgx.Tx, write func() error) error {
	if guard, ok := ctx.Value(contextKey{}).(Guard); ok {
		return guard.Run(ctx, tx, write)
	}
	return write()
}

// Check is Run in a transaction of its own that is always rolled back, for a
// change that takes several transactions to make: write does at once what
// they will come to.
func Check(ctx context.Context, db interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}, write func(tx pgx.Tx) error) error {
	guard, ok := ctx.Value(contextKey{}).(Guard)
	if !ok {
		return nil
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := guard.Lock(ctx, tx); err != nil {
		return err
	}
	return guard.Run(ctx, tx, func() error { return write(tx) })
}
