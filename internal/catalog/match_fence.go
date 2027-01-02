package catalog

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrMatchSuperseded means an Identify chose the title's match after the
// refresh writing now had read the previous one, so the write was dropped. It
// comes with ErrItemNotFound when the title is no longer stored under the ID
// the refresh knows.
var ErrMatchSuperseded = errors.New("the title's match was corrected after this refresh read it")

// matchFence holds a refresh to the match it read. A refresh asks its
// providers for minutes without holding a lock, and an Identify can commit
// meanwhile. Every Identify stamps the title's identity_chosen_at, so each
// write of the refresh compares that stamp under the title's row lock.
type matchFence struct {
	mu         sync.Mutex
	contentID  string // "" while the refresh has no stored title
	chosenAt   *time.Time
	others     map[string]*time.Time // see NoteMergeTarget
	superseded error
}

type matchFenceKey struct{}

// WithMatchFence fences the writes made under the returned context to the
// match contentID holds now. Call it before reading anything the refresh is
// based on. An ID with no stored title fences nothing until FenceMergeTarget
// names one.
func WithMatchFence(ctx context.Context, pool *pgxpool.Pool, contentID string) (context.Context, error) {
	fence := &matchFence{}
	ctx = context.WithValue(ctx, matchFenceKey{}, fence)
	if pool == nil || contentID == "" {
		return ctx, nil
	}
	var chosenAt *time.Time
	err := pool.QueryRow(ctx, `SELECT identity_chosen_at FROM media_items WHERE content_id = $1`, contentID).Scan(&chosenAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return ctx, nil
	}
	if err != nil {
		return ctx, fmt.Errorf("reading the match of %s: %w", contentID, err)
	}
	fence.contentID, fence.chosenAt = contentID, chosenAt
	return ctx, nil
}

// WithMatchFenceAt is WithMatchFence for a title whose identity_chosen_at the
// caller read together with its match.
func WithMatchFenceAt(ctx context.Context, contentID string, chosenAt *time.Time) context.Context {
	return context.WithValue(ctx, matchFenceKey{}, &matchFence{contentID: contentID, chosenAt: chosenAt})
}

// WithoutMatchFence lifts the caller's fence, for an Identify: it sets the
// match the fence compares.
func WithoutMatchFence(ctx context.Context) context.Context {
	return context.WithValue(ctx, matchFenceKey{}, (*matchFence)(nil))
}

func matchFenceOf(ctx context.Context) *matchFence {
	fence, _ := ctx.Value(matchFenceKey{}).(*matchFence)
	return fence
}

// MatchFenceErr returns the ErrMatchSuperseded a write under ctx already met,
// so a caller that logs write failures and goes on can stop.
func MatchFenceErr(ctx context.Context) error {
	fence := matchFenceOf(ctx)
	if fence == nil {
		return nil
	}
	fence.mu.Lock()
	defer fence.mu.Unlock()
	return fence.superseded
}

// FencedContentID is the ID the fenced title has now, following the merges and
// renames the refresh made itself, or "".
func FencedContentID(ctx context.Context) string {
	fence := matchFenceOf(ctx)
	if fence == nil {
		return ""
	}
	fence.mu.Lock()
	defer fence.mu.Unlock()
	return fence.contentID
}

// GuardMatchTx fails with ErrMatchSuperseded when an Identify chose the fenced
// title's match since the fence read it, or the title is gone. It locks the
// title's row, so an Identify waits for tx and then replaces what it wrote.
// Without a fence it does nothing.
//
// Call it where the transaction's other writers take the title's row: first,
// except in episode writes, which take it last (refreshSeriesAirDates).
func GuardMatchTx(ctx context.Context, tx pgx.Tx) error {
	return checkMatch(ctx, tx, ` FOR NO KEY UPDATE`)
}

// GuardMatchMoveTx is GuardMatchTx for a transaction that renames or deletes
// the title. It takes the lock that needs at once: raising a weaker one
// deadlocks with a scan that has just added an episode to the title.
func GuardMatchMoveTx(ctx context.Context, tx pgx.Tx) error {
	return checkMatch(ctx, tx, ` FOR UPDATE`)
}

// NoteMergeTarget remembers the match contentID holds now, for GuardMergeTx.
// Call it before reading the match that makes contentID the title to merge
// with: a correction is then either seen by that read or found by the guard.
func NoteMergeTarget(ctx context.Context, pool *pgxpool.Pool, contentID string) error {
	fence := matchFenceOf(ctx)
	if fence == nil || pool == nil {
		return nil
	}
	var chosenAt *time.Time
	err := pool.QueryRow(ctx, `SELECT identity_chosen_at FROM media_items WHERE content_id = $1`, contentID).Scan(&chosenAt)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("reading the match of %s: %w", contentID, err)
	}
	fence.mu.Lock()
	defer fence.mu.Unlock()
	if fence.others == nil {
		fence.others = make(map[string]*time.Time)
	}
	fence.others[contentID] = chosenAt
	return nil
}

// FenceMergeTarget points the context's fence at contentID, for a new match
// that is written to the title it found. It uses the match NoteMergeTarget
// remembered: one read now could be a correction made since.
func FenceMergeTarget(ctx context.Context, pool *pgxpool.Pool, contentID string) error {
	fence := matchFenceOf(ctx)
	if fence == nil || pool == nil {
		return nil
	}
	fence.mu.Lock()
	defer fence.mu.Unlock()
	chosenAt, noted := fence.others[contentID]
	if !noted {
		return fmt.Errorf("the match of %s was not noted before it was read", contentID)
	}
	fence.contentID, fence.chosenAt = contentID, chosenAt
	return nil
}

// GuardMergeTx fails when an Identify chose the match of one of ids since
// NoteMergeTarget. The refresh is about to merge its title with that one, and
// would then write what it fetched over the correction. The error is not
// ErrMatchSuperseded: the refresh's own title still needs its match, which
// another try finds.
func GuardMergeTx(ctx context.Context, tx pgx.Tx, ids ...string) error {
	fence := matchFenceOf(ctx)
	if fence == nil {
		return nil
	}
	for _, id := range ids {
		fence.mu.Lock()
		notedAt, noted := fence.others[id]
		own := fence.contentID == id
		fence.mu.Unlock()
		if !noted || own {
			continue
		}
		var chosenAt *time.Time
		err := tx.QueryRow(ctx, `SELECT identity_chosen_at FROM media_items WHERE content_id = $1 FOR NO KEY UPDATE`, id).Scan(&chosenAt)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("checking the match of %s: %w", id, err)
		}
		if err == nil && !sameInstant(chosenAt, notedAt) {
			return fmt.Errorf("not merging with %s: its match was corrected meanwhile", id)
		}
	}
	return nil
}

// CheckMatch is GuardMatchTx for a refresh that has nothing to write.
func CheckMatch(ctx context.Context, pool *pgxpool.Pool) error {
	if pool == nil {
		return nil
	}
	return checkMatch(ctx, pool, "")
}

// matchReader is the pool or a transaction.
type matchReader interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func checkMatch(ctx context.Context, q matchReader, lock string) error {
	fence := matchFenceOf(ctx)
	if fence == nil {
		return nil
	}
	fence.mu.Lock()
	contentID, readAt, superseded := fence.contentID, fence.chosenAt, fence.superseded
	fence.mu.Unlock()
	if superseded != nil || contentID == "" {
		return superseded
	}
	var chosenAt *time.Time
	err := q.QueryRow(ctx, `SELECT identity_chosen_at FROM media_items WHERE content_id = $1`+lock, contentID).Scan(&chosenAt)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		err = fmt.Errorf("%s: %w: %w", contentID, ErrMatchSuperseded, ErrItemNotFound)
	case err != nil:
		return fmt.Errorf("checking the match of %s: %w", contentID, err)
	case sameInstant(chosenAt, readAt):
		return nil
	default:
		err = fmt.Errorf("%s: %w", contentID, ErrMatchSuperseded)
	}
	fence.mu.Lock()
	defer fence.mu.Unlock()
	fence.superseded = err
	return err
}

func sameInstant(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// FollowMatchTx keeps the fence on a title the refresh itself merges or
// renames from one ID to another in tx, once the rows have moved. Call the
// returned function after tx commits.
func FollowMatchTx(ctx context.Context, tx pgx.Tx, from, to string) (func(), error) {
	fence := matchFenceOf(ctx)
	if fence == nil {
		return func() {}, nil
	}
	// A merge onto the fenced title can bring the other title's stamp.
	if id := FencedContentID(ctx); id == "" || (id != from && id != to) {
		return func() {}, nil
	}
	var chosenAt *time.Time
	if err := tx.QueryRow(ctx, `SELECT identity_chosen_at FROM media_items WHERE content_id = $1`, to).Scan(&chosenAt); err != nil {
		return nil, fmt.Errorf("reading the match of %s after its move: %w", to, err)
	}
	return func() {
		fence.mu.Lock()
		defer fence.mu.Unlock()
		fence.contentID, fence.chosenAt = to, chosenAt
	}, nil
}

// execMatchFenced runs a write of one statement, in a transaction with
// GuardMatchTx when ctx carries a fence. A write that waits for the title's row
// can be the one PostgreSQL ends when an Identify and a scan deadlock, so it is
// retried.
func execMatchFenced(ctx context.Context, pool *pgxpool.Pool, sql string, args ...any) (pgconn.CommandTag, error) {
	if FencedContentID(ctx) == "" {
		return pool.Exec(ctx, sql, args...)
	}
	var tag pgconn.CommandTag
	err := retryOnDeadlock(ctx, func() error {
		return pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
			if err := GuardMatchTx(ctx, tx); err != nil {
				return err
			}
			var err error
			tag, err = tx.Exec(ctx, sql, args...)
			return err
		})
	})
	return tag, err
}
