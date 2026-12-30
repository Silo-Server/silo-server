// Package invitations implements pre-provisioned invitations: a single-use
// capability token carrying the access decisions the admin made at send time.
// An emailed invitation is bound to one address and the invitee only chooses
// a password; a link invitation has no address until the invitee enters one
// at accept. Either way the address becomes the username.
//
// Design: docs/architecture/invitations-onboarding.md
package invitations

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/onboarding"
)

// Sentinel errors for invitation operations.
var (
	ErrNotFound = errors.New("invitation not found")
	// ErrNotClaimable reports a lost final claim or stale resend admission.
	// Initial public token lookup/accept eligibility uses ErrNotFound.
	ErrNotClaimable = errors.New("invitation is no longer claimable")
)

// Repository owns the invitations table.
type Repository struct {
	pool *pgxpool.Pool
}

// NewRepository creates a Repository backed by the given pool.
func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{pool: pool}
}

// NewToken mints a raw claim token and its SHA-256 hex digest for at-rest
// storage. The raw token is embedded in the emailed link and never stored.
func NewToken() (token, tokenHash string, err error) {
	token, tokenHash, err = auth.NewLinkToken()
	if err != nil {
		return "", "", fmt.Errorf("generate invitation token: %w", err)
	}
	return token, tokenHash, nil
}

// HashToken returns the at-rest digest of a claim token.
func HashToken(token string) string {
	return auth.HashLinkToken(token)
}

// invitationColumns are the table columns plus the joined inviter name.
const invitationColumns = `
	i.id, COALESCE(i.email, ''), COALESCE(i.delivery, ''), i.token_hash, i.role, i.access_group_id, i.library_ids,
	i.create_profile, i.show_tour, i.note, i.invited_by,
	COALESCE(u.username, ''),
	i.expires_at, i.accepted_at, i.accepted_user_id, i.revoked_at,
	i.created_at, i.updated_at`

const invitationFrom = ` FROM invitations i LEFT JOIN users u ON u.id = i.invited_by `

func scanInvitation(row pgx.Row) (*models.Invitation, error) {
	var inv models.Invitation
	err := row.Scan(
		&inv.ID, &inv.Email, &inv.Delivery, &inv.TokenHash, &inv.Role, &inv.AccessGroupID,
		&inv.LibraryIDs, &inv.CreateProfile, &inv.ShowTour, &inv.Note,
		&inv.InvitedBy, &inv.InvitedByName,
		&inv.ExpiresAt, &inv.AcceptedAt, &inv.AcceptedUserID, &inv.RevokedAt,
		&inv.CreatedAt, &inv.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("scanning invitation: %w", err)
	}
	return &inv, nil
}

// Create inserts a new invitation, first revoking any live invitation for
// the same address so "re-invite supersedes" holds atomically (backed by the
// invitations_one_pending_idx partial unique index). Returns the stored row;
// the raw token is the caller's to deliver and is not retrievable later. An
// access group that does not exist is refused with access.ErrGroupNotFound.
func (r *Repository) Create(ctx context.Context, input models.CreateInvitationInput, tokenHash string) (*models.Invitation, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin create invitation: %w", err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // rollback after commit is a no-op

	if err := lockAccessChoices(ctx, tx, input.LibraryIDs, input.AccessGroupID); err != nil {
		return nil, err
	}
	inv, err := createInvitation(ctx, tx, input, tokenHash)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit create invitation: %w", err)
	}
	return inv, nil
}

// Resend only replaces the requested current invitation. A stale administrator
// request cannot revive revoked history or supersede a newer link.
func (r *Repository) Resend(ctx context.Context, id int64, input models.CreateInvitationInput, tokenHash string) (*models.Invitation, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
	// Read the access choices unlocked to lock them before the invitation row.
	// Only a group's delete changes the group, and that revokes the invitation
	// too. A library's delete only removes that library.
	current, err := scanInvitation(tx.QueryRow(ctx, `SELECT `+invitationColumns+invitationFrom+`WHERE i.id=$1`, id))
	if err != nil {
		return nil, err
	}
	if err := lockAccessChoices(ctx, tx, current.LibraryIDs, current.AccessGroupID); err != nil {
		if errors.Is(err, access.ErrGroupNotFound) {
			return nil, ErrNotClaimable
		}
		return nil, err
	}
	prior, err := scanInvitation(tx.QueryRow(ctx, `SELECT `+invitationColumns+invitationFrom+`WHERE i.id=$1 FOR UPDATE OF i`, id))
	if err != nil {
		return nil, err
	}
	if prior.AcceptedAt != nil || prior.RevokedAt != nil {
		return nil, ErrNotClaimable
	}
	// Access choices come from the locked source, never a stale service read.
	// A link invitation stays a link invitation: there is no address to email.
	// Nothing supersedes it by address, so revoke the replaced link here.
	if prior.Email == "" {
		input.Delivery = models.InvitationDeliveryLink
		if _, err := tx.Exec(ctx, `UPDATE invitations SET revoked_at=clock_timestamp(), updated_at=clock_timestamp() WHERE id=$1`, id); err != nil {
			return nil, fmt.Errorf("revoking replaced link invitation: %w", err)
		}
	}
	input.Email, input.Role, input.AccessGroupID = prior.Email, prior.Role, prior.AccessGroupID
	input.LibraryIDs, input.CreateProfile, input.ShowTour, input.Note = prior.LibraryIDs, prior.CreateProfile, prior.ShowTour, prior.Note
	inv, err := createInvitation(ctx, tx, input, tokenHash)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit resend invitation: %w", err)
	}
	return inv, nil
}

// lockAccessChoices keeps the libraries and the group from being deleted until
// tx ends. Take it before any invitation row lock: a group delete locks the
// group, then its invitations. Libraries come first because a library delete
// locks its own row, then writes access_groups, which a group write blocks.
func lockAccessChoices(ctx context.Context, tx pgx.Tx, libraryIDs []int, groupID *int64) error {
	if len(libraryIDs) > 0 {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM media_folders WHERE id = ANY($1) FOR KEY SHARE`, libraryIDs); err != nil {
			return fmt.Errorf("locking invitation libraries: %w", err)
		}
	}
	if groupID == nil {
		return nil
	}
	var locked int64
	err := tx.QueryRow(ctx, `SELECT id FROM access_groups WHERE id=$1 FOR KEY SHARE`, *groupID).Scan(&locked)
	if errors.Is(err, pgx.ErrNoRows) {
		return access.ErrGroupNotFound
	}
	if err != nil {
		return fmt.Errorf("locking invitation access group: %w", err)
	}
	return nil
}

func createInvitation(ctx context.Context, tx pgx.Tx, input models.CreateInvitationInput, tokenHash string) (*models.Invitation, error) {
	// Whoever holds the link becomes an administrator.
	if input.Role == models.RoleAdmin {
		if err := auth.RequireFreshSecondFactor(ctx, tx, int(input.InvitedBy)); err != nil {
			return nil, err
		}
	}
	// A link invitation has no address yet: nothing to supersede or check.
	if input.Email != "" {
		if err := supersedeForAddress(ctx, tx, input.Email); err != nil {
			return nil, err
		}
	}
	row := tx.QueryRow(ctx, `
		WITH inserted AS (
			INSERT INTO invitations (
				email, token_hash, role, access_group_id, library_ids,
				create_profile, show_tour, note, invited_by, expires_at, delivery
			) VALUES (NULLIF($1, ''), $2, $3, $4, $5, $6, $7, $8, $9, $10, NULLIF($11, ''))
			RETURNING *
		)
		SELECT `+invitationColumns+` FROM inserted i LEFT JOIN users u ON u.id = i.invited_by`,
		input.Email, tokenHash, input.Role, input.AccessGroupID, input.LibraryIDs,
		input.CreateProfile, input.ShowTour, input.Note, input.InvitedBy, input.ExpiresAt, input.Delivery,
	)
	inv, err := scanInvitation(row)
	if err != nil {
		return nil, err
	}
	return inv, nil
}

// supersedeForAddress revokes the live invitation for email and refuses an
// address that already has an account. Lock/supersede first, so an acceptance
// winning this row lock is visible to the following account check. A failure
// rolls the supersession back.
func supersedeForAddress(ctx context.Context, tx pgx.Tx, email string) error {
	_, err := tx.Exec(ctx, `UPDATE invitations SET revoked_at=clock_timestamp(), updated_at=clock_timestamp()
 WHERE email=$1 AND accepted_at IS NULL AND revoked_at IS NULL`, email)
	if err != nil {
		return fmt.Errorf("superseding prior invitation: %w", err)
	}
	var taken bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE email=$1 OR username=$2)`, auth.NormalizeEmail(email), auth.NormalizeUsername(email)).Scan(&taken); err != nil {
		return err
	}
	if taken {
		return ErrEmailTaken
	}
	return nil
}

// RecordEmailOutcome replaces email_unconfirmed once the send outcome is
// known. A row already past email_unconfirmed is left alone.
func (r *Repository) RecordEmailOutcome(ctx context.Context, id int64, delivery string) error {
	_, err := r.pool.Exec(ctx, `UPDATE invitations SET delivery=$2, updated_at=clock_timestamp()
 WHERE id=$1 AND delivery='email_unconfirmed'`, id, delivery)
	if err != nil {
		return fmt.Errorf("recording invitation delivery: %w", err)
	}
	return nil
}

// GetByID retrieves an invitation by its numeric ID.
func (r *Repository) GetByID(ctx context.Context, id int64) (*models.Invitation, error) {
	row := r.pool.QueryRow(ctx, `SELECT `+invitationColumns+invitationFrom+`WHERE i.id = $1`, id)
	return scanInvitation(row)
}

// GetByTokenHash retrieves an invitation by the digest of its claim token.
func (r *Repository) GetByTokenHash(ctx context.Context, tokenHash string) (*models.Invitation, error) {
	row := r.pool.QueryRow(ctx, `SELECT `+invitationColumns+invitationFrom+`WHERE i.token_hash = $1`, tokenHash)
	return scanInvitation(row)
}

// List returns all invitations, newest first.
func (r *Repository) List(ctx context.Context) ([]*models.Invitation, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+invitationColumns+invitationFrom+`ORDER BY i.created_at DESC`)
	if err != nil {
		return nil, fmt.Errorf("listing invitations: %w", err)
	}
	defer rows.Close()

	var invitations []*models.Invitation
	for rows.Next() {
		inv, err := scanInvitation(rows)
		if err != nil {
			return nil, err
		}
		invitations = append(invitations, inv)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating invitations: %w", err)
	}
	return invitations, nil
}

// Accept serializes token eligibility with account/profile provisioning. The
// final wall-clock expiry check is the claim's linearization point; all effects
// roll back together if the invitation expires while the transaction waits.
func (r *Repository) Accept(ctx context.Context, tokenHash string, provision func(*models.Invitation, pgx.Tx) (*models.User, error)) (*models.User, error) {
	return r.AcceptAs(ctx, tokenHash, nil, provision)
}

// AcceptAs is Accept for a token that may be a link invitation. For one,
// linkAddress supplies the address the invitee entered (nil reports
// ErrEmailRequired), and every other live invitation for that address is
// revoked before provision runs. Taking those row locks before the account
// insert keeps the lock order of emailed acceptance (invitation row, then
// account), so a concurrent claim of both cannot deadlock.
func (r *Repository) AcceptAs(ctx context.Context, tokenHash string, linkAddress func() (string, error), provision func(*models.Invitation, pgx.Tx) (*models.User, error)) (*models.User, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
	if err := auth.LockServerSettingsInTransaction(ctx, tx); err != nil {
		return nil, err
	}
	inv, err := scanInvitation(tx.QueryRow(ctx, `SELECT `+invitationColumns+invitationFrom+`WHERE i.token_hash=$1 FOR UPDATE OF i`, tokenHash))
	if err != nil {
		return nil, err
	}
	if linkAddress == nil {
		linkAddress = func() (string, error) { return "", ErrEmailRequired }
	}
	user, err := claimTx(ctx, tx, inv, linkAddress, provision)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit accept invitation: %w", err)
	}
	return user, nil
}

// ClaimByIDTx claims the invitation with this ID in the caller's
// transaction, as AcceptAs claims one by token: an app code's join, which
// creates its account in the same transaction as the app's keys.
func (r *Repository) ClaimByIDTx(ctx context.Context, tx pgx.Tx, id int64, linkAddress func() (string, error), provision func(*models.Invitation, pgx.Tx) (*models.User, error)) (*models.User, error) {
	if err := auth.LockServerSettingsInTransaction(ctx, tx); err != nil {
		return nil, err
	}
	inv, err := scanInvitation(tx.QueryRow(ctx, `SELECT `+invitationColumns+invitationFrom+`WHERE i.id=$1 FOR UPDATE OF i`, id))
	if err != nil {
		return nil, err
	}
	return claimTx(ctx, tx, inv, linkAddress, provision)
}

// LockClaimableByTokenTx locks a claimable invitation by token hash in the
// caller's transaction and refuses one that can't be claimed (ErrNotFound)
// or a server with local password sign-in off (auth.ErrLocalLoginDisabled,
// under the settings lock): the checks claimTx starts with, for issuing an
// app code.
func (r *Repository) LockClaimableByTokenTx(ctx context.Context, tx pgx.Tx, tokenHash string) (*models.Invitation, error) {
	if err := auth.LockServerSettingsInTransaction(ctx, tx); err != nil {
		return nil, err
	}
	inv, err := scanInvitation(tx.QueryRow(ctx, `SELECT `+invitationColumns+invitationFrom+`WHERE i.token_hash=$1 FOR UPDATE OF i`, tokenHash))
	if err != nil {
		return nil, err
	}
	if err := checkClaimableTx(ctx, tx, inv); err != nil {
		return nil, err
	}
	return inv, nil
}

// InTx runs fn in one transaction.
func (r *Repository) InTx(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, r.pool, fn)
}

// checkClaimableTx refuses an invitation that is no longer pending at the
// database's wall clock, and every claim while local password sign-in is
// off. inv's row is locked.
func checkClaimableTx(ctx context.Context, tx pgx.Tx, inv *models.Invitation) error {
	var eligible bool
	if err := tx.QueryRow(ctx, `SELECT accepted_at IS NULL AND revoked_at IS NULL AND expires_at > clock_timestamp() FROM invitations WHERE id=$1`, inv.ID).Scan(&eligible); err != nil {
		return err
	}
	if !eligible {
		return ErrNotFound
	}
	return auth.EnsureLocalPasswordLoginAllowedInTransaction(ctx, tx)
}

// claimTx is the claim both accept and an app code's join make. The caller
// took the settings lock, then inv's row: it re-checks the invitation, provisions the account and marks the
// invitation accepted. For a link invitation linkAddress supplies the
// address the account takes, and every other live invitation for that
// address is revoked before provision runs; an empty address (a join with no
// email) supersedes nothing. Every claim, and every app code issue, takes the
// settings lock before any invitation row, so two claims run one after the
// other and the other invitations' rows locked here can't close a cycle.
func claimTx(ctx context.Context, tx pgx.Tx, inv *models.Invitation, linkAddress func() (string, error), provision func(*models.Invitation, pgx.Tx) (*models.User, error)) (*models.User, error) {
	if err := checkClaimableTx(ctx, tx, inv); err != nil {
		return nil, err
	}
	// A link invitation's account takes the entered address. Any other live
	// invitation for it could no longer be accepted, so revoke it as creating
	// one would.
	if inv.Email == "" {
		address, err := linkAddress()
		if err != nil {
			return nil, err
		}
		if address != "" {
			if _, err := tx.Exec(ctx, `UPDATE invitations SET revoked_at=clock_timestamp(), updated_at=clock_timestamp()
 WHERE email=$1 AND id<>$2 AND accepted_at IS NULL AND revoked_at IS NULL`, address, inv.ID); err != nil {
				return nil, fmt.Errorf("superseding invitations for accepted address: %w", err)
			}
		}
	}
	user, err := provision(inv, tx)
	if err != nil {
		return nil, err
	}
	// Store the choice with the account even when the profile will be
	// created later or the first sign-in has to happen on another device.
	if !inv.ShowTour {
		if _, err := tx.Exec(ctx, `UPDATE users SET invitation_skipped_tour=$2 WHERE id=$1`, user.ID, onboarding.TourID); err != nil {
			return nil, fmt.Errorf("saving invitation tour choice: %w", err)
		}
	}
	// A link invitation records the address its account took, if any.
	tag, err := tx.Exec(ctx, `UPDATE invitations SET accepted_at=clock_timestamp(), accepted_user_id=$2, email=COALESCE(email, NULLIF($3, '')), updated_at=clock_timestamp()
 WHERE id=$1 AND accepted_at IS NULL AND revoked_at IS NULL AND expires_at > clock_timestamp()`, inv.ID, user.ID, user.Email)
	if err != nil {
		return nil, fmt.Errorf("accepting invitation: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return nil, ErrNotClaimable
	}
	return user, nil
}

// SkippedTour reports whether the invitation opted the primary profile out of this tour.
func (r *Repository) SkippedTour(ctx context.Context, userID int, tourID string) (bool, error) {
	var skipped bool
	err := r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM users WHERE id=$1 AND invitation_skipped_tour=$2)`, userID, tourID).Scan(&skipped)
	return skipped, err
}

// Revoke marks an invitation revoked. Idempotent: revoking an already
// revoked or accepted invitation succeeds without changing its state.
func (r *Repository) Revoke(ctx context.Context, id int64) error {
	tag, err := r.pool.Exec(ctx, `
		UPDATE invitations SET revoked_at = now(), updated_at = now()
		WHERE id = $1 AND accepted_at IS NULL AND revoked_at IS NULL`, id)
	if err != nil {
		return fmt.Errorf("revoking invitation: %w", err)
	}
	if tag.RowsAffected() == 0 {
		if _, err := r.GetByID(ctx, id); err != nil {
			return ErrNotFound
		}
	}
	return nil
}

// Delete removes an invitation row entirely. Used by admins to clear
// history; revocation is the normal path.
func (r *Repository) Delete(ctx context.Context, id int64) error {
	tag, err := r.pool.Exec(ctx, `DELETE FROM invitations WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("deleting invitation: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// PageKey preserves database precision when continuing the administrator list.
type PageKey struct {
	CreatedAt time.Time `json:"created_at"`
	ID        int64     `json:"id"`
}

// ListPage returns a bounded keyset page without loading the entire history.
func (r *Repository) ListPage(ctx context.Context, after *PageKey, limit int) ([]*models.Invitation, bool, error) {
	if limit < 1 || limit > 200 {
		return nil, false, errors.New("invalid invitation page limit")
	}
	query := `SELECT ` + invitationColumns + invitationFrom
	args := []any{limit + 1}
	if after != nil {
		query += `WHERE (i.created_at,i.id) < ($2,$3) `
		args = append(args, after.CreatedAt, after.ID)
	}
	rows, err := r.pool.Query(ctx, query+`ORDER BY i.created_at DESC,i.id DESC LIMIT $1`, args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	result := make([]*models.Invitation, 0, limit+1)
	for rows.Next() {
		inv, err := scanInvitation(rows)
		if err != nil {
			return nil, false, err
		}
		result = append(result, inv)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	more := len(result) > limit
	if more {
		result = result[:limit]
	}
	return result, more, nil
}
