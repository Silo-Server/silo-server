package profileavatar

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/database/pglock"
	"github.com/Silo-Server/silo-server/internal/imageutil"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

var (
	// ErrBusy means the account's lock was not taken within the wait, or the
	// pool or the database failed while taking it. The caller may retry.
	ErrBusy = errors.New("profileavatar: the account's avatar lock is busy")
	// ErrLockLost means the lock's session failed a check before a write or a
	// delete, so the lock may have been released. Nothing more was written.
	ErrLockLost = errors.New("profileavatar: the account's avatar lock was lost")
	// ErrAccountGone means the account no longer exists.
	ErrAccountGone = errors.New("profileavatar: the account no longer exists")
)

// avatarLockNamespace is "SILA", the high half of the avatar lock key. The
// low half is the account's user id (the 64-bit form of the library refresh
// lock's key).
const avatarLockNamespace = 0x53494C41

// lockPoll is how often a waiter retries the lock. A waiter holds no pool
// connection between tries.
const lockPoll = 10 * time.Millisecond

func lockKey(userID int) int64 {
	return int64(avatarLockNamespace)<<32 | int64(uint32(userID)) //nolint:gosec // users.id is a positive 32-bit serial
}

// acquire polls pglock.TryAcquire until the lock is taken, the wait ends or
// the request ends. Each try and each pause run under the wait, so a pool
// with no free connection cannot hold one attempt past it.
func (a *Avatars) acquire(ctx context.Context, userID int) (*pglock.Lock, error) {
	if a.db == nil {
		return nil, ErrBusy
	}
	waitCtx, cancel := context.WithTimeout(ctx, a.lockWait)
	defer cancel()
	for {
		lock, ok, err := pglock.TryAcquire(waitCtx, a.db, lockKey(userID))
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("%w: %w", ErrBusy, err)
		}
		if ok {
			return lock, nil
		}
		timer := time.NewTimer(lockPoll)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, ErrBusy
		case <-timer.C:
		}
	}
}

// Held is the avatar lock of one account while a callback runs, or, when the
// service is disabled, a stand-in that takes no lock.
type Held struct {
	a      *Avatars
	userID int
	// lock and conn are nil when the service is disabled. conn is captured
	// when the lock is taken, so a call after a failed check closed the
	// session returns an error instead of dereferencing a closed pool entry.
	lock   *pglock.Lock
	conn   *pgx.Conn
	caller userstore.UserStore
	bound  userstore.UserStore
	// deadline bounds the work that outlives the request (Settle, Remove). A
	// write sets it when the lock is taken; a delete leaves it zero, and the
	// first such work after the delete sets it (detached).
	deadline time.Time
}

// lockMode is how run holds the lock around its callback.
type lockMode int

const (
	// modeWrite bounds the callback by HeldBound from when the lock is taken.
	modeWrite lockMode = iota
	// modeUpload is modeWrite plus a check that the account still exists.
	modeUpload
	// modeDelete runs the callback on the caller's context, so a large
	// cascade can finish; HeldBound starts with the removal after it.
	modeDelete
)

// WithLock takes userID's avatar lock, runs fn under it and releases it.
// store is the caller's ordinary store, opened before the lock. fn runs on a
// context that ends HeldBound after the lock was taken; Settle, Remove and the
// release outlive the request but not that bound. A service that is disabled
// takes no lock and runs fn at once.
func (a *Avatars) WithLock(ctx context.Context, userID int, store userstore.UserStore, fn func(ctx context.Context, h *Held) error) error {
	return a.run(ctx, userID, store, modeWrite, fn)
}

// WithUploadLock is WithLock plus a check, on the lock's connection, that the
// account still exists; a missing account returns ErrAccountGone and runs no
// fn.
func (a *Avatars) WithUploadLock(ctx context.Context, userID int, store userstore.UserStore, fn func(ctx context.Context, h *Held) error) error {
	return a.run(ctx, userID, store, modeUpload, fn)
}

// WithDeleteLock is WithLock for a profile delete: fn runs on ctx, without
// the HeldBound deadline, so a delete with a large cascade can finish. A
// waiter still gives up after its own wait. Remove after the delete gets the
// bound from when it starts.
func (a *Avatars) WithDeleteLock(ctx context.Context, userID int, store userstore.UserStore, fn func(ctx context.Context, h *Held) error) error {
	return a.run(ctx, userID, store, modeDelete, fn)
}

func (a *Avatars) run(ctx context.Context, userID int, store userstore.UserStore, mode lockMode, fn func(ctx context.Context, h *Held) error) error {
	if !a.Enabled() {
		return fn(ctx, &Held{a: a, userID: userID, caller: store})
	}
	lock, err := a.acquire(ctx, userID)
	if err != nil {
		return err
	}
	defer a.release(ctx, lock, userID)

	h := &Held{a: a, userID: userID, lock: lock, conn: lock.Conn().Conn(), caller: store}
	if binder, ok := a.users.(userstore.SessionBinder); ok {
		if bound, ok := binder.BindSession(a.db, h.conn, userID); ok {
			h.bound = bound
		}
	}
	if mode == modeDelete {
		return fn(ctx, h)
	}
	h.deadline = time.Now().Add(a.heldBound)
	heldCtx, cancel := context.WithDeadline(ctx, h.deadline)
	defer cancel()
	if mode == modeUpload {
		if err := h.accountExists(heldCtx); err != nil {
			return err
		}
	}
	return fn(heldCtx, h)
}

// WithAccountDelete takes userID's avatar lock and runs del with the lock's
// connection, so the account's delete shares the lock's session. del runs on
// ctx, without the HeldBound deadline, so a large cascade can finish. Only
// when del returns nil does it remove every avatar file of the account, within
// HeldBound from then; a failed or refused delete removes none and returns
// del's error unchanged. It is for an enabled service and returns an error on
// a disabled one.
func (a *Avatars) WithAccountDelete(ctx context.Context, userID int, del func(ctx context.Context, session pglock.Session) error) error {
	if !a.Enabled() {
		return errors.New("profileavatar: account delete under the avatar lock needs an avatar store")
	}
	lock, err := a.acquire(ctx, userID)
	if err != nil {
		return err
	}
	defer a.release(ctx, lock, userID)

	h := &Held{a: a, userID: userID, lock: lock, conn: lock.Conn().Conn()}
	if err := del(ctx, h.conn); err != nil {
		return err
	}
	h.removePrefix(ctx, artworkkey.AvatarPrefix+strconv.Itoa(userID)+"/", "")
	return nil
}

func (a *Avatars) release(ctx context.Context, lock *pglock.Lock, userID int) {
	if err := lock.Release(context.WithoutCancel(ctx)); err != nil {
		slog.WarnContext(ctx, "releasing the avatar lock failed", "component", "profileavatar", "user_id", userID, "error", err)
	}
}

// accountExists reports ErrAccountGone for a user id with no account.
func (h *Held) accountExists(ctx context.Context) error {
	var exists bool
	if err := h.conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE id = $1)`, h.userID).Scan(&exists); err != nil {
		return fmt.Errorf("%w: checking the account: %w", ErrLockLost, err)
	}
	if !exists {
		return ErrAccountGone
	}
	return nil
}

// Store is the store the callback uses under the lock: the caller's store
// bound to the lock's connection when the provider binds, else the caller's
// store itself.
func (h *Held) Store() userstore.UserStore {
	if h.bound != nil {
		return h.bound
	}
	return h.caller
}

// Check reports ErrLockLost when the lock's session has failed. A bound
// store's writes run on the lock's own connection and fail with it, and a
// disabled service holds no lock, so both return nil.
func (h *Held) Check(ctx context.Context) error {
	if h.lock == nil || h.bound != nil {
		return nil
	}
	return h.lockCheck(ctx)
}

// lockCheck runs Lock.Check and wraps its failure as ErrLockLost.
func (h *Held) lockCheck(ctx context.Context) error {
	if err := h.lock.Check(ctx); err != nil {
		return fmt.Errorf("%w: %w", ErrLockLost, err)
	}
	return nil
}

// WriteRef checks the lock and writes the profile's avatar reference through
// Store; a disabled service only writes.
func (h *Held) WriteRef(ctx context.Context, profileID, ref string) error {
	return h.WriteRefWithSource(ctx, profileID, ref, nil)
}

// WriteRefWithSource records the original file hash with the stored avatar revision.
func (h *Held) WriteRefWithSource(ctx context.Context, profileID, ref string, sourceHash *string) error {
	if err := h.Check(ctx); err != nil {
		return err
	}
	return h.Store().UpdateProfile(ctx, profileID, userstore.UpdateProfileInput{Avatar: &ref, AvatarSourceSHA256: sourceHash})
}

// detached is ctx for work that must outlive the request after the reference
// commit, bounded by the time the lock may be held. After a delete, which
// holds the lock without that bound, the bound starts here.
func (h *Held) detached(ctx context.Context) (context.Context, context.CancelFunc) {
	if h.deadline.IsZero() {
		h.deadline = time.Now().Add(h.a.heldBound)
	}
	return context.WithDeadline(context.WithoutCancel(ctx), h.deadline)
}

// Publish writes an uploaded version's two files. It first deletes the
// retirement markers the new version and the displaced one carry, so neither
// is retired while the other is current, then writes each file under a lock
// check that runs after the store's own wait, just before the write is sent.
// A failed check returns ErrLockLost and writes nothing more; a failed marker
// delete returns the store's error. A disabled service does nothing.
func (h *Held) Publish(ctx context.Context, profileID, revision, displacedRef string, variants []imageutil.Variant) error {
	if h.lock == nil {
		return nil
	}
	if _, err := blobstore.DeleteChecked(ctx, h.a.store, publishMarkerKeys(h.userID, profileID, revision, displacedRef), h.lockCheck); err != nil {
		return err
	}
	for _, variant := range variants {
		if err := blobstore.PutChecked(ctx, h.a.store, artworkkey.AvatarKey(h.userID, profileID, revision, variant.Key), variant.Data, h.lockCheck); err != nil {
			return err
		}
	}
	return nil
}

// Settle runs the retention pass after the reference commit: it reads the
// profile back, takes the database's time on the lock's connection and
// retires replaced versions. It logs and returns nothing; a failure leaves
// the files for a later pass.
func (h *Held) Settle(ctx context.Context, profileID, displacedRef string) {
	if h.lock == nil {
		return
	}
	ctx, cancel := h.detached(ctx)
	defer cancel()
	profile, err := h.Store().GetProfile(ctx, profileID)
	if err != nil || profile == nil {
		slog.WarnContext(ctx, "profile avatar pass skipped: the profile could not be read back",
			"component", "profileavatar", "user_id", h.userID, "profile_id", profileID, "error", err)
		return
	}
	var now time.Time
	if err := h.conn.QueryRow(ctx, `SELECT now()`).Scan(&now); err != nil {
		slog.WarnContext(ctx, "profile avatar pass skipped: the database time could not be read",
			"component", "profileavatar", "user_id", h.userID, "profile_id", profileID, "error", err)
		return
	}
	passCtx, passCancel := context.WithTimeout(ctx, passBound)
	defer passCancel()
	retire(passCtx, h.a.store, profilePrefix(h.userID, profileID), profile.Avatar, displacedRef, now, h.lock.Check)
}

// Remove deletes every file of the profile's avatar: the images and the
// retirement markers. It lists the prefix, then deletes exactly the listed
// keys under the lock check, so a file written after the listing is never
// deleted. A failure logs a warning and leaves the rest. A disabled service
// does nothing.
func (h *Held) Remove(ctx context.Context, profileID string) {
	if h.lock == nil {
		return
	}
	h.removePrefix(ctx, profilePrefix(h.userID, profileID)+"/", profileID)
}

// removePrefix deletes every key listed under prefix. profileID only names the
// profile in a warning; the account's own removal passes "".
func (h *Held) removePrefix(ctx context.Context, prefix, profileID string) {
	ctx, cancel := h.detached(ctx)
	defer cancel()
	objects, _, err := h.a.store.List(ctx, prefix, "", 0)
	if err != nil {
		slog.WarnContext(ctx, "removing avatar files failed: listing",
			"component", "profileavatar", "user_id", h.userID, "profile_id", profileID, "error", err)
		return
	}
	if len(objects) == 0 {
		return
	}
	keys := make([]string, len(objects))
	for i, object := range objects {
		keys[i] = object.Key
	}
	if _, err := blobstore.DeleteChecked(ctx, h.a.store, keys, h.lockCheck); err != nil {
		slog.WarnContext(ctx, "removing avatar files failed: deleting",
			"component", "profileavatar", "user_id", h.userID, "profile_id", profileID, "error", err)
	}
}
