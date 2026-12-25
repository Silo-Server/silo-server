package downloads

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	// transferHold is how long an admitted transfer holds its concurrent slot
	// without being renewed. A server or proxy sending the file renews it
	// every transferHoldRenewal and must stop sending when the hold ends:
	// the slot may be another transfer's from then on.
	transferHold        = 90 * time.Second
	transferHoldRenewal = 30 * time.Second
)

// TransferKey names one client's transfer of one file. Every range request of
// a download has the same key, so a download manager that opens many
// connections takes one slot.
type TransferKey struct {
	UserID    int
	ProfileID string
	// ClientKey tells an account's clients apart: a device ID, or else the
	// login session. Never an address, which changes during a transfer.
	ClientKey   string
	MediaFileID int
	// DownloadID is the registered download being sent, or empty for a direct
	// one. A registered download was charged to the period quota when it was
	// created; a direct one is charged here.
	DownloadID string
}

// TransferHold is an admitted transfer.
type TransferHold struct {
	ID string
	// Until is when sending must stop unless the hold is renewed. It is
	// measured on this process's clock from before the database was asked, so
	// it never outlasts the slot.
	Until time.Time
	// Charged reports that this admission charged the period quota, so a
	// request that then sends nothing can give the charge back.
	Charged bool
	// Expires is the slot's end on the database clock. It names this
	// admission: every later one moves it.
	Expires time.Time
}

// AdmitTransfer takes or renews key's concurrent slot. It returns
// ErrConcurrentLimitReached or ErrPeriodLimitReached when the account has none
// left. A transfer that still holds its slot is never refused. With no limit
// set there is nothing to hold, and the zero TransferHold never runs out.
func (l *QuantityLimiter) AdmitTransfer(ctx context.Context, key TransferKey) (TransferHold, error) {
	return l.admitTransfer(ctx, key, false)
}

// CheckTransfer reports whether AdmitTransfer would admit key now, without
// taking a slot.
func (l *QuantityLimiter) CheckTransfer(ctx context.Context, key TransferKey) error {
	_, err := l.admitTransfer(ctx, key, true)
	return err
}

func (l *QuantityLimiter) admitTransfer(ctx context.Context, key TransferKey, checkOnly bool) (TransferHold, error) {
	l.mu.RLock()
	limits := transferLimits{concurrent: l.maxConcurrent, period: l.periodDuration}
	if limits.period > 0 {
		limits.perPeriod = l.maxPerPeriod
	}
	l.mu.RUnlock()
	if limits.concurrent <= 0 && limits.perPeriod <= 0 {
		return TransferHold{}, nil
	}
	for {
		hold, err := l.repo.tryAdmitTransfer(ctx, key, limits, checkOnly)
		if !errors.Is(err, errQuotaBusy) {
			return hold, err
		}
		select {
		case <-time.After(quotaLockPoll):
		case <-ctx.Done():
			return TransferHold{}, ctx.Err()
		}
	}
}

type transferLimits struct {
	concurrent, perPeriod int
	period                time.Duration
}

// LimitRetryAfter is how many seconds a client refused with err should wait
// before it asks again, or 0 when err is no download limit. A concurrent slot
// frees within transferHold of a transfer's last byte; a period charge ends
// when it leaves the period, which is hours or days.
func LimitRetryAfter(err error) int {
	switch {
	case errors.Is(err, ErrConcurrentLimitReached):
		return int(transferHoldRenewal.Seconds())
	case errors.Is(err, ErrPeriodLimitReached):
		return int(time.Hour.Seconds())
	}
	return 0
}

// ContinueTransfer renews the slot of the transfer id names, whose key only the
// database keeps. It returns ErrTransferSlotLost when there is none any more.
func (l *QuantityLimiter) ContinueTransfer(ctx context.Context, id string) (TransferHold, error) {
	var key TransferKey
	err := l.repo.pool.QueryRow(ctx, `SELECT user_id, profile_id, client_key, media_file_id, download_id
		FROM download_transfers WHERE id = $1`, id).Scan(&key.UserID, &key.ProfileID, &key.ClientKey, &key.MediaFileID, &key.DownloadID)
	if errors.Is(err, pgx.ErrNoRows) {
		return TransferHold{}, ErrTransferSlotLost
	}
	if err != nil {
		return TransferHold{}, fmt.Errorf("read download transfer: %w", err)
	}
	return l.AdmitTransfer(ctx, key)
}

// errQuotaBusy reports that another request holds the account's quota lock.
var errQuotaBusy = errors.New("download quota lock is busy")

// tryAdmitTransfer makes one admission decision in one transaction, under the
// lock download creation takes (WithUserQuotaLock), so the two cannot both use
// an account's last slot. It never waits for that lock while it holds a pool
// connection: the holder needs one to finish, and enough waiters would hang
// every download.
func (r *Repository) tryAdmitTransfer(ctx context.Context, key TransferKey, limits transferLimits, checkOnly bool) (TransferHold, error) {
	hold := TransferHold{Until: time.Now().Add(transferHold)}
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var locked bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1, $2)`, int32(downloadQuotaLockClassID), int32(key.UserID)).Scan(&locked); err != nil { //nolint:gosec // both fit: a constant and a serial user ID
			return fmt.Errorf("lock download quota: %w", err)
		}
		if !locked {
			return errQuotaBusy
		}
		var live, charged bool
		err := tx.QueryRow(ctx, `SELECT id, expires_at > now(),
				COALESCE($5 > 0 AND charged_at > now() - $6::interval, false)
			FROM download_transfers WHERE user_id = $1 AND profile_id = $2 AND client_key = $3 AND media_file_id = $4`,
			key.UserID, key.ProfileID, key.ClientKey, key.MediaFileID, limits.perPeriod, limits.period).Scan(&hold.ID, &live, &charged)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read download transfer: %w", err)
		}
		if hold.ID == "" {
			hold.ID = uuid.NewString()
		}
		if !live && limits.concurrent > 0 {
			active, err := countActive(ctx, tx, key.UserID, key.DownloadID)
			if err != nil {
				return err
			}
			if active >= limits.concurrent {
				return ErrConcurrentLimitReached
			}
		}
		if key.DownloadID == "" && !live && !charged {
			if hold.Charged, err = chargePeriod(ctx, tx, key, limits); err != nil {
				return err
			}
		}
		if checkOnly {
			return nil
		}
		err = tx.QueryRow(ctx, `INSERT INTO download_transfers (id, user_id, profile_id, client_key, media_file_id, download_id, charged_at, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, CASE WHEN $7 THEN now() END, now() + $8::interval)
			ON CONFLICT (user_id, profile_id, client_key, media_file_id) DO UPDATE SET
				download_id = excluded.download_id, expires_at = excluded.expires_at,
				charged_at = COALESCE(excluded.charged_at, download_transfers.charged_at)
			RETURNING expires_at`,
			hold.ID, key.UserID, key.ProfileID, key.ClientKey, key.MediaFileID, key.DownloadID, hold.Charged, transferHold).Scan(&hold.Expires)
		if err != nil {
			return fmt.Errorf("save download transfer: %w", err)
		}
		// An ended transfer is kept only while its file counts as paid for.
		if _, err := tx.Exec(ctx, `DELETE FROM download_transfers WHERE user_id = $1 AND expires_at < now() - interval '1 hour'
				AND (charged_at IS NULL OR charged_at < now() - $2::interval)`, key.UserID, limits.period); err != nil {
			return fmt.Errorf("delete ended transfers: %w", err)
		}
		return nil
	})
	if err != nil {
		return TransferHold{}, err
	}
	return hold, nil
}

// chargePeriod decides whether a direct download of key's file is a new use of
// the period quota. An account pays for a file once per period, whichever of
// its clients asks again.
func chargePeriod(ctx context.Context, tx pgx.Tx, key TransferKey, limits transferLimits) (bool, error) {
	var paid bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM download_transfers
		WHERE user_id = $1 AND media_file_id = $2 AND charged_at > now() - $3::interval)`,
		key.UserID, key.MediaFileID, limits.period).Scan(&paid); err != nil {
		return false, fmt.Errorf("read period charge: %w", err)
	}
	if paid {
		return false, nil
	}
	if limits.perPeriod > 0 {
		used, err := countSince(ctx, tx, key.UserID, time.Now().Add(-limits.period))
		if err != nil {
			return false, err
		}
		if used >= limits.perPeriod {
			return false, ErrPeriodLimitReached
		}
	}
	return true, nil
}

// ReleaseTransfer gives hold's slot back before it runs out, unless another
// request of the transfer took or renewed the slot since. sent reports whether
// the client got any of the file; when it got none, the period charge this
// admission made goes back too.
func (r *Repository) ReleaseTransfer(ctx context.Context, hold TransferHold, sent bool) error {
	if _, err := r.pool.Exec(ctx, `UPDATE download_transfers SET expires_at = now(),
			charged_at = CASE WHEN $2 THEN NULL ELSE charged_at END
		WHERE id = $1 AND expires_at = $3`, hold.ID, hold.Charged && !sent, hold.Expires); err != nil {
		return fmt.Errorf("release download transfer: %w", err)
	}
	return nil
}
