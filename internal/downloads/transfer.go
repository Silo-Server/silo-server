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
	// transferRenewalMargin is far longer than a renewal takes to commit.
	transferRenewalMargin = 10 * time.Second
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
	// one.
	DownloadID string
}

// TransferHold is an admitted transfer.
type TransferHold struct {
	ID string
	// Until is when sending must stop unless the hold is renewed. It is
	// measured on this process's clock from before the database was asked, so
	// it never outlasts the slot.
	Until time.Time
}

// AdmitTransfer takes key's concurrent slot for one response, or joins the
// other responses that hold it. It returns ErrConcurrentLimitReached or
// ErrPeriodLimitReached when the account has none left. Each admitted response
// ends with ReleaseTransfer. With no limit set there is nothing to hold, and
// the zero TransferHold never runs out.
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
		// A row whose slot ran out keeps only what it was charged. now() is when
		// this transaction began, and the slot may have been given back since.
		var live bool
		var chargedAt *time.Time
		err := tx.QueryRow(ctx, `SELECT id, expires_at > clock_timestamp(), CASE WHEN charged_at > now() - $5::interval THEN charged_at END
			FROM download_transfers WHERE user_id = $1 AND profile_id = $2 AND client_key = $3 AND media_file_id = $4
			FOR UPDATE`,
			key.UserID, key.ProfileID, key.ClientKey, key.MediaFileID, limits.period).Scan(&hold.ID, &live, &chargedAt)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read download transfer: %w", err)
		}
		if !live {
			// A new name, so the responses of the ended transfer can neither
			// renew nor release this one.
			hold.ID = uuid.NewString()
			if limits.concurrent > 0 {
				// The download's own row holds the slot it is about to use.
				active, err := countActive(ctx, tx, key.UserID, awaitsSendingPredicate, []string{key.DownloadID}, nil)
				if err != nil {
					return err
				}
				if active >= limits.concurrent {
					return ErrConcurrentLimitReached
				}
			}
			if chargedAt == nil {
				if chargedAt, err = chargePeriod(ctx, tx, key, limits); err != nil {
					return err
				}
			}
		}
		if checkOnly {
			return nil
		}
		if live {
			// Not now(): a renewal may have committed since this transaction
			// began, and its response may send until then.
			_, err = tx.Exec(ctx, `UPDATE download_transfers SET open_responses = open_responses + 1, expires_at = clock_timestamp() + $2::interval WHERE id = $1`,
				hold.ID, transferHold)
		} else {
			// A response that never reported its end may have sent the file, so
			// the charge stays.
			_, err = tx.Exec(ctx, `INSERT INTO download_transfers (id, user_id, profile_id, client_key, media_file_id, download_id, charged_at, expires_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, now() + $8::interval)
				ON CONFLICT (user_id, profile_id, client_key, media_file_id) DO UPDATE SET
					id = excluded.id, download_id = excluded.download_id, charged_at = excluded.charged_at,
					expires_at = excluded.expires_at, open_responses = 1, sent = false,
					settled = (download_transfers.settled OR download_transfers.sent OR download_transfers.open_responses > 0) AND excluded.charged_at IS NOT DISTINCT FROM download_transfers.charged_at`,
				hold.ID, key.UserID, key.ProfileID, key.ClientKey, key.MediaFileID, key.DownloadID, chargedAt, transferHold)
		}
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

// chargePeriod returns when a download of key's file counts toward the period
// quota from. An account pays for a file once per period, whichever of its
// clients asks again and whether it registered the file or not: all of them
// share the time it was first paid for. A registered download is never refused
// here, however long ago it was registered, since registering it was the
// charge; it is noted so that deleting or canceling the registration does not
// give back a file that was sent.
func chargePeriod(ctx context.Context, tx pgx.Tx, key TransferKey, limits transferLimits) (*time.Time, error) {
	var paidAt *time.Time
	if key.DownloadID != "" {
		if err := tx.QueryRow(ctx, `SELECT min(created_at) FROM downloads WHERE id = $1 AND media_file_id = $2`, key.DownloadID, key.MediaFileID).Scan(&paidAt); err != nil {
			return nil, fmt.Errorf("read registration charge: %w", err)
		}
		// A proxy's link outlives a registration that was deleted, or that now
		// names another file. Neither pays for the link's file.
		if paidAt != nil {
			return paidAt, nil
		}
	}
	now := time.Now()
	since := now.Add(-limits.period)
	if err := tx.QueryRow(ctx, `SELECT LEAST(
			(SELECT min(created_at) FROM downloads WHERE user_id = $1 AND media_file_id = $3 AND `+paidDownloadPredicate+`),
			(SELECT min(charged_at) FROM download_transfers WHERE user_id = $1 AND media_file_id = $3 AND charged_at >= $2))`,
		key.UserID, since, key.MediaFileID).Scan(&paidAt); err != nil {
		return nil, fmt.Errorf("read period charge: %w", err)
	}
	if paidAt != nil {
		return paidAt, nil
	}
	if limits.perPeriod > 0 {
		used, err := countSince(ctx, tx, key.UserID, since)
		if err != nil {
			return nil, err
		}
		if used >= limits.perPeriod {
			return nil, ErrPeriodLimitReached
		}
	}
	return &now, nil
}

// ContinueTransfer renews the slot id names for a response that is still open.
// It returns ErrTransferSlotLost once the slot ran out: the response had to
// stop by then, and another transfer may have it. A slot about to run out is
// not renewed either, because an admission could not see that in time. The
// clock is read again after a wait for the row.
func (r *Repository) ContinueTransfer(ctx context.Context, id string) (TransferHold, error) {
	hold := TransferHold{ID: id, Until: time.Now().Add(transferHold)}
	tag, err := r.pool.Exec(ctx, `UPDATE download_transfers SET expires_at = clock_timestamp() + $2::interval WHERE id = $1 AND expires_at > clock_timestamp() + $3::interval`, id, transferHold, transferRenewalMargin)
	if err != nil {
		return TransferHold{}, fmt.Errorf("renew download transfer: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return TransferHold{}, ErrTransferSlotLost
	}
	return hold, nil
}

// TransferEnd is how one response of a transfer ended.
type TransferEnd struct {
	// Sent says the client got some of the file.
	Sent bool `json:"sent,omitempty"`
	// Whole says it got all of it. After a part, the client may ask for the
	// next one, so the slot stays until it runs out.
	Whole bool `json:"whole,omitempty"`
}

// ReleaseTransfer ends one response of the transfer id names. The last one to
// end frees the slot when the client has the whole file, or nothing of it; in
// that case the file is not charged either.
func (r *Repository) ReleaseTransfer(ctx context.Context, id string, end TransferEnd) error {
	if _, err := r.pool.Exec(ctx, `UPDATE download_transfers SET
			open_responses = open_responses - 1, sent = sent OR $2,
			expires_at = CASE WHEN open_responses <= 1 AND ($3 OR NOT (sent OR $2)) THEN LEAST(expires_at, now()) ELSE expires_at END,
			charged_at = CASE WHEN open_responses <= 1 AND NOT (sent OR $2 OR settled) THEN NULL ELSE charged_at END
		WHERE id = $1`, id, end.Sent, end.Whole); err != nil {
		return fmt.Errorf("release download transfer: %w", err)
	}
	return nil
}
