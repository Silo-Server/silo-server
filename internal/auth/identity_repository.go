package auth

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// LinkedIdentity is one external identity linked to a Silo account: the
// plugin installation, the provider's exact subject, and what the provider
// last said about the person.
type LinkedIdentity struct {
	ID              int64
	InstallationID  int
	ExternalSubject string
	UserID          int
	Issuer          string
	Username        string
	Email           string
	DisplayName     string
	LinkedAt        time.Time
	LastSignInAt    *time.Time
	// LastCheckedAt and LastCheckStatus are the latest provider answer about
	// the identity: a sign-in (active) or a re-check (see ProviderRecheck).
	// Nil and "" before the first.
	LastCheckedAt   *time.Time
	LastCheckStatus string
}

type dbQuerier interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	QueryRow(context.Context, string, ...any) pgx.Row
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

const identityColumns = `id, plugin_installation_id, external_subject, user_id, issuer, username, email,
	display_name, linked_at, last_sign_in_at, last_checked_at, last_check_status`

func scanIdentity(row pgx.Row) (*LinkedIdentity, error) {
	var identity LinkedIdentity
	if err := row.Scan(&identity.ID, &identity.InstallationID, &identity.ExternalSubject, &identity.UserID,
		&identity.Issuer, &identity.Username, &identity.Email, &identity.DisplayName,
		&identity.LinkedAt, &identity.LastSignInAt, &identity.LastCheckedAt, &identity.LastCheckStatus); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrIdentityNotFound
		}
		return nil, fmt.Errorf("scanning external identity: %w", err)
	}
	return &identity, nil
}

// lockExternalSubject serializes every write about one (installation,
// subject) pair across nodes for the rest of the transaction, so two first
// sign-ins of the same person cannot both create an account.
func lockExternalSubject(ctx context.Context, tx pgx.Tx, installationID int, subject string) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		fmt.Sprintf("silo:auth-identity:%d:%s", installationID, subject)); err != nil {
		return fmt.Errorf("locking external identity: %w", err)
	}
	return nil
}

func identityBySubject(ctx context.Context, db dbQuerier, installationID int, subject string) (*LinkedIdentity, error) {
	return scanIdentity(db.QueryRow(ctx, `SELECT `+identityColumns+`
		FROM plugin_auth_identities
		WHERE plugin_installation_id = $1 AND external_subject = $2`, installationID, subject))
}

func accountHasIdentityAt(ctx context.Context, db dbQuerier, userID, installationID int) (bool, error) {
	var exists bool
	err := db.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM plugin_auth_identities WHERE user_id = $1 AND plugin_installation_id = $2)`,
		userID, installationID).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("checking linked identities: %w", err)
	}
	return exists, nil
}

func listIdentitiesForUser(ctx context.Context, db dbQuerier, userID int) ([]LinkedIdentity, error) {
	rows, err := db.Query(ctx, `SELECT `+identityColumns+`
		FROM plugin_auth_identities WHERE user_id = $1 ORDER BY linked_at, id`, userID)
	if err != nil {
		return nil, fmt.Errorf("listing external identities: %w", err)
	}
	defer rows.Close()
	identities := []LinkedIdentity{}
	for rows.Next() {
		identity, err := scanIdentity(rows)
		if err != nil {
			return nil, err
		}
		identities = append(identities, *identity)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing external identities: %w", err)
	}
	return identities, nil
}

// lockIdentitiesBeforeSessions locks one account's provider identities, in
// id order. It takes a single account: an account holds at most one
// identity at an installation, so an uninstall, which deletes an
// installation's identities in an order of its own, meets at most one of the
// rows locked here. Every transaction that writes an account's device sign-in
// requests or login sessions and may meet a plugin uninstall locks the
// account row, then calls this before touching those rows: revocation,
// account delete, approving and collecting a device sign-in. A profile
// delete takes the same statement in pgstore (LockSignInIdentities). An uninstall
// deletes the identities first, so it waits here, or this waits for it,
// instead of the two deadlocking on requests and sessions. forDelete takes
// the lock that deleting them needs. Otherwise the lock only stops an
// uninstall or unlink from deleting them meanwhile. Unlinking an identity,
// the provider re-check and opening a provider sign-in's session
// (lockOAuthIdentity) lock the identity FOR UPDATE and so wait for it, as
// they already wait on the account row; account resolution's non-key update
// of the identity after a sign-in does not.
func lockIdentitiesBeforeSessions(ctx context.Context, db sessionExecQuerier, userID int, forDelete bool) error {
	return pgstore.LockSignInIdentities(ctx, db, userID, forDelete)
}

// usableIdentityCount counts links whose installation and sign-in binding
// are enabled. A disabled provider cannot be a fallback after unlinking.
func usableIdentityCount(ctx context.Context, db rowQuerier, userID int, excludeID int64) (int, error) {
	var count int
	err := db.QueryRow(ctx, `SELECT COUNT(*) FROM plugin_auth_identities i
		JOIN plugin_installations p ON p.id = i.plugin_installation_id AND p.enabled
		WHERE i.user_id = $1 AND i.id <> $2 AND EXISTS (
			SELECT 1 FROM plugin_auth_bindings b WHERE b.plugin_installation_id = p.id AND b.enabled)`,
		userID, excludeID).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("counting enabled sign-in identities: %w", err)
	}
	return count, nil
}

// insertIdentity writes a new link. signedIn records the sign-in that
// created it, which is also a provider check that answered active; an
// administrator link has neither yet. A link the account's holder or an
// administrator makes (fenced) takes an answer sequence value, so a sign-in
// the provider answered before the link existed (for an earlier link of the
// same subject, say) is not applied to it. A link a sign-in makes for itself
// starts at 0, so an overlapping sign-in of the same person still signs in.
func insertIdentity(ctx context.Context, db dbQuerier, userID, installationID int, identity ExternalIdentity, signedIn, fenced bool) (*LinkedIdentity, error) {
	return scanIdentity(db.QueryRow(ctx, `
		INSERT INTO plugin_auth_identities (
			plugin_installation_id, external_subject, user_id, issuer, username, email, display_name,
			linked_at, last_sign_in_at, last_checked_at, last_check_status, last_authenticated_at, answer_seq
		) VALUES ($1, $2, $3, $4, $5, $6, $7, NOW(), CASE WHEN $8 THEN NOW() END, CASE WHEN $8 THEN NOW() END,
			CASE WHEN $8 THEN $9 ELSE '' END, CASE WHEN $8 THEN NOW() END, CASE WHEN $10 THEN `+answerSeq+` ELSE 0 END)
		RETURNING `+identityColumns,
		installationID, identity.Subject, userID, identity.Issuer, identity.Username, identity.Email,
		identity.DisplayName, signedIn, CheckStatusActive, fenced))
}

// recordIdentitySignIn refreshes what the provider said about the person
// and stamps the sign-in. The provider just vouched for the person, so it
// also counts as a check that answered active: the next re-check is due one
// interval from now. It also supersedes a pending refusal.
func recordIdentitySignIn(ctx context.Context, db dbQuerier, id int64, identity ExternalIdentity) error {
	if _, err := db.Exec(ctx, `
		UPDATE plugin_auth_identities
		SET issuer = $2, username = $3, email = $4, display_name = $5,
			last_sign_in_at = NOW(), last_checked_at = NOW(), last_check_status = $6,
			last_authenticated_at = NOW(), pending_refusal = '', updated_at = NOW()
		WHERE id = $1`,
		id, identity.Issuer, identity.Username, identity.Email, identity.DisplayName, CheckStatusActive); err != nil {
		return fmt.Errorf("recording external sign-in: %w", err)
	}
	return nil
}

// deleteIdentity deletes one of the account's identities. The caller holds
// the account row lock. The identity row is locked first, then the app keys
// bound to it are revoked and the sessions they opened end: a key bound to a
// gone identity can never sign in again. Identity before keys and sessions
// is the order every key path takes, and the order a plugin uninstall's
// cascade takes the identity and the sessions it clears; revoking first
// would deadlock with an uninstall. Nothing else that deletes an identity
// (that cascade) touches key rows; those keys are revoked at their next use.
func deleteIdentity(ctx context.Context, db dbQuerier, userID int, identityID int64) (*LinkedIdentity, []string, error) {
	if _, err := identityForUser(ctx, db, userID, identityID); err != nil {
		return nil, nil, err
	}
	ended, err := revokeIdentityKeysTx(ctx, db, userID, identityID)
	if err != nil {
		return nil, nil, err
	}
	removed, err := scanIdentity(db.QueryRow(ctx, `
		DELETE FROM plugin_auth_identities WHERE id = $1 AND user_id = $2
		RETURNING `+identityColumns, identityID, userID))
	return removed, ended, err
}

func identityByID(ctx context.Context, db dbQuerier, id int64) (*LinkedIdentity, error) {
	return scanIdentity(db.QueryRow(ctx, `SELECT `+identityColumns+` FROM plugin_auth_identities WHERE id = $1`, id))
}

func identityForUser(ctx context.Context, db dbQuerier, userID int, identityID int64) (*LinkedIdentity, error) {
	return scanIdentity(db.QueryRow(ctx, `SELECT `+identityColumns+`
		FROM plugin_auth_identities WHERE id = $1 AND user_id = $2 FOR UPDATE`, identityID, userID))
}
