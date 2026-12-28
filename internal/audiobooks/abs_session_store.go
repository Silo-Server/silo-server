package audiobooks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/cache"
)

// absTokenTouchThrottle bounds how often a token's last_seen_at is refreshed.
// TouchToken fires on every authenticated /abs/* request and updates a single
// per-token row; without throttling a request burst serialized on that row's
// lock (the same hot-row pattern as device last_seen).
const absTokenTouchThrottle = 5 * time.Minute

// ABSSessionStore implements abs.TokenStore on the abs_sessions table
// (migration 147). Each JTI is stored as a SHA-256 `token_hash`; revocation
// sets `revoked_at`. The table stores integer user_id, so we parse the
// string UserID from ABSToken back to int.
//
// Every token records the login session its sign-in opened (auth_session_id)
// and is live only while that session is (absLoginLiveSQL), so whatever ends
// the login session ends the app's access and refresh with it.
type ABSSessionStore struct {
	Pool *pgxpool.Pool

	touchOnce sync.Once
	touched   *cache.TTLCache[struct{}]
}

// absLoginIDSQL is the login session of the abs_sessions row aliased alias.
// During a rolling upgrade a server older than the link stores a rotated
// token without it but in its sign-in's family, whose other rows name the
// session; only such a row costs the second lookup. NULL when a sign-in was
// made on such a server, so nothing recorded its session.
func absLoginIDSQL(alias string) string {
	return `COALESCE(` + alias + `.auth_session_id, (SELECT f.auth_session_id FROM abs_sessions f
		WHERE f.user_id = ` + alias + `.user_id AND f.profile_id = ` + alias + `.profile_id
		  AND f.family_id = ` + alias + `.family_id AND f.auth_session_id IS NOT NULL LIMIT 1))`
}

// absLoginLiveSQL is the condition that the login session of the abs_sessions
// row aliased alias is live: auth.SessionRepository.IsValid's predicate. A
// session row that is gone is not live. Of a sign-in with no known login
// session only an unexpired access token passes: ending its session can't
// reach it, so its sockets and playback must end with that token, and
// IssueTokens refuses to renew it. Never NULL, so callers may negate it.
func absLoginLiveSQL(alias string) string {
	id := absLoginIDSQL(alias)
	return `((` + id + ` IS NULL AND ` + alias + `.token_type = 'access' AND COALESCE(` + alias + `.expires_at > now(), FALSE))
		OR EXISTS (SELECT 1 FROM auth_sessions login
		WHERE login.id = ` + id + ` AND login.user_id = ` + alias + `.user_id
		  AND login.revoked_at IS NULL AND login.expires_at > now()))`
}

// IssueTokens inserts newly minted JTIs into abs_sessions in one transaction
// that holds the account's users row FOR SHARE. Every sign-out everywhere
// (auth.RevokeSignInsInTransaction, an admin's sign-out) locks that row
// before it revokes the account's tokens and login sessions, and so does a
// logout that revokes a whole profile (RevokeTokensForPrincipal). So either
// the revocation committed first and the check of from below sees it, or it
// waits for this commit and its revoking UPDATE sees the new rows. A
// password sign-in is the exception for a logout, which leaves its source,
// the login session, live. A disabled account gets no new tokens. Duplicate
// tokens are silently ignored (ON CONFLICT DO NOTHING).
//
// The tokens record the source's login session, which must be live and is
// kept from expiring before they do: the app never refreshes that session
// itself.
func (s *ABSSessionStore) IssueTokens(ctx context.Context, from abs.TokenSource, tokens ...abs.ABSToken) error {
	if len(tokens) == 0 {
		return errors.New("abs_session_store: no tokens to issue")
	}
	uid, err := strconv.Atoi(tokens[0].UserID)
	if err != nil {
		return fmt.Errorf("abs_session_store: invalid user id %q: %w", tokens[0].UserID, err)
	}
	for _, tok := range tokens[1:] {
		if tok.UserID != tokens[0].UserID {
			return fmt.Errorf("abs_session_store: tokens for users %q and %q issued together", tokens[0].UserID, tok.UserID)
		}
	}
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var enabled bool
		err := tx.QueryRow(ctx, `SELECT enabled FROM users WHERE id = $1 FOR SHARE`, uid).Scan(&enabled)
		if errors.Is(err, pgx.ErrNoRows) {
			return abs.ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("abs_session_store: lock account: %w", err)
		}
		if !enabled {
			return abs.ErrNotFound
		}
		successor := rotatedTo(tokens)
		fallbackFamily := successor
		if fallbackFamily == "" {
			fallbackFamily = tokens[0].JTI
		}
		familyID, loginSessionID, live, err := tokenSourceLive(ctx, tx, uid, from, successor, fallbackFamily)
		if err != nil {
			return err
		}
		if !live {
			return abs.ErrNotFound
		}
		if live, err = extendLoginSession(ctx, tx, uid, loginSessionID, tokens); err != nil {
			return err
		}
		if !live {
			return abs.ErrNotFound
		}
		if familyID == "" {
			familyID = fallbackFamily
		}
		for _, tok := range tokens {
			tokFamily := tok.FamilyID
			if tokFamily == "" {
				tokFamily = familyID
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO abs_sessions
				  (user_id, profile_id, token_hash, token_type, expires_at, device_id, device_name, client_name, client_version, last_seen_at, family_id, auth_session_id)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, now(), NULLIF($10, ''), $11)
				ON CONFLICT (token_hash) DO NOTHING`,
				uid,
				tok.ProfileID,
				absTokenHash(tok.JTI),
				tok.Type,
				tok.ExpiresAt,
				tok.JTI, // device_id: use the JTI as a stable device key
				"",      // device_name: unknown at login time
				"abs-compat",
				"",
				tokFamily,
				loginSessionID,
			); err != nil {
				return fmt.Errorf("abs_session_store: insert token: %w", err)
			}
		}
		return nil
	})
}

// extendLoginSession moves the login session's expiry to the last of the
// tokens' and reports whether the session is live. It never revives one that
// was revoked or has expired, also while this transaction waited for a lock:
// now() is when the transaction began.
func extendLoginSession(ctx context.Context, tx pgx.Tx, uid int, id string, tokens []abs.ABSToken) (bool, error) {
	var until time.Time
	for _, tok := range tokens {
		if tok.ExpiresAt.After(until) {
			until = tok.ExpiresAt
		}
	}
	tag, err := tx.Exec(ctx, `
		UPDATE auth_sessions SET expires_at = GREATEST(expires_at, $3)
		WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL AND expires_at > clock_timestamp()`, id, uid, until)
	if err != nil {
		return false, fmt.Errorf("abs_session_store: extend login session: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// rotatedTo is the JTI of the refresh token among tokens, which a rotation
// records as the presented token's successor; "" when there is none.
func rotatedTo(tokens []abs.ABSToken) string {
	for _, tok := range tokens {
		if tok.Type == "refresh" {
			return tok.JTI
		}
	}
	return ""
}

// tokenSourceLive reports whether the credential new tokens for uid are
// minted from is still live (returning its family_id when present, and the
// login session it came from, whose own state the caller checks), revoking
// from.JTI when from.Rotate is set and recording successor as the refresh
// token that replaced it. Row-level locking on from.JTI serializes rotations
// and grace reissues against EndSignIn. When a pre-upgrade row has no
// family_id yet, fallbackFamily is stamped onto it and onto its legacy
// sibling tokens issued in the same transaction (matching created_at) so
// ending the rotated sign-in revokes the pre-upgrade access token as well.
//
// A token with no known login session (absLoginIDSQL) is not renewed: its
// sign-in must be repeated.
func tokenSourceLive(ctx context.Context, tx pgx.Tx, uid int, from abs.TokenSource, successor, fallbackFamily string) (familyID, loginSessionID string, live bool, err error) {
	switch {
	case from.JTI != "":
		var (
			profileID string
			createdAt time.Time
		)
		hash := absTokenHash(from.JTI)
		err = tx.QueryRow(ctx, `
			SELECT a.profile_id, a.created_at, COALESCE(a.family_id, ''), COALESCE(`+absLoginIDSQL("a")+`, '')
			FROM abs_sessions a
			WHERE a.token_hash = $1 AND a.user_id = $2 AND a.revoked_at IS NULL
			FOR UPDATE OF a`, hash, uid).Scan(&profileID, &createdAt, &familyID, &loginSessionID)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "", false, nil
		}
		if err != nil {
			return "", "", false, fmt.Errorf("abs_session_store: check token source: %w", err)
		}
		if loginSessionID == "" {
			return "", "", false, nil
		}
		if familyID == "" && fallbackFamily != "" {
			familyID = fallbackFamily
			if _, err = tx.Exec(ctx, `
				UPDATE abs_sessions SET family_id = $4
				WHERE user_id = $1 AND profile_id = $2 AND created_at = $3 AND family_id IS NULL`,
				uid, profileID, createdAt, familyID); err != nil {
				return "", "", false, fmt.Errorf("abs_session_store: backfill legacy token family: %w", err)
			}
		}
		if from.Rotate {
			if _, err = tx.Exec(ctx, `
				UPDATE abs_sessions SET revoked_at = now(), replaced_by = NULLIF($3, '')
				WHERE token_hash = $1 AND user_id = $2 AND revoked_at IS NULL`,
				hash, uid, successor); err != nil {
				return "", "", false, fmt.Errorf("abs_session_store: rotate token source: %w", err)
			}
		}
		live = true
	case from.LoginSessionID != "":
		loginSessionID, live = from.LoginSessionID, true
	default:
		return "", "", false, errors.New("abs_session_store: tokens issued with no source credential")
	}
	return familyID, loginSessionID, live, nil
}

// GetTokenByJTI looks up an abs_sessions row by the SHA-256 hash of its JTI.
// Returns abs.ErrNotFound when the row doesn't exist. A token whose login
// session has ended reads as revoked.
func (s *ABSSessionStore) GetTokenByJTI(ctx context.Context, jti string) (abs.ABSToken, error) {
	var (
		uid       int
		profileID string
		expiresAt *time.Time
		tok       abs.ABSToken
	)
	row := s.Pool.QueryRow(ctx, `
		SELECT a.user_id, a.profile_id, a.token_type, a.expires_at,
		       COALESCE(a.revoked_at, CASE WHEN NOT `+absLoginLiveSQL("a")+` THEN now() END),
		       COALESCE(a.replaced_by, ''), COALESCE(a.family_id, '')
		FROM abs_sessions a
		WHERE a.token_hash = $1`, absTokenHash(jti))
	err := row.Scan(&uid, &profileID, &tok.Type, &expiresAt, &tok.RevokedAt, &tok.ReplacedBy, &tok.FamilyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return abs.ABSToken{}, abs.ErrNotFound
	}
	if err != nil {
		return abs.ABSToken{}, fmt.Errorf("abs_session_store: get token: %w", err)
	}
	tok.JTI = jti
	tok.ID = jti
	tok.UserID = strconv.Itoa(uid)
	tok.ProfileID = profileID
	if expiresAt != nil {
		tok.ExpiresAt = *expiresAt
	}
	return tok, nil
}

// RevokeTokenByJTI sets revoked_at to now() for the given JTI.
// Idempotent: revoking an already-revoked token is a no-op.
func (s *ABSSessionStore) RevokeTokenByJTI(ctx context.Context, jti string) error {
	_, err := s.Pool.Exec(ctx, `
		UPDATE abs_sessions SET revoked_at = now()
		WHERE token_hash = $1 AND revoked_at IS NULL`, absTokenHash(jti))
	if err != nil {
		return fmt.Errorf("abs_session_store: revoke token: %w", err)
	}
	return nil
}

// RevokeTokensForPrincipal revokes every live token of a profile. It locks the
// account's users row first, the lock IssueTokens shares: tokens being issued
// are committed before the UPDATE looks for rows to revoke, and a refresh that
// waits for this transaction finds its source token revoked. A sign-in that
// waits still succeeds: its source is its own login session.
func (s *ABSSessionStore) RevokeTokensForPrincipal(ctx context.Context, userID, profileID string) error {
	uid, err := strconv.Atoi(userID)
	if err != nil {
		return fmt.Errorf("abs_session_store: invalid user id %q: %w", userID, err)
	}
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		// A separate statement, so the UPDATE's snapshot is taken after the
		// wait. NO KEY leaves inserts that reference the account unblocked.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM users WHERE id = $1 FOR NO KEY UPDATE`, uid); err != nil {
			return fmt.Errorf("abs_session_store: lock account: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE abs_sessions
			SET revoked_at = now()
			WHERE user_id = $1 AND profile_id = $2 AND revoked_at IS NULL`,
			uid, profileID,
		); err != nil {
			return fmt.Errorf("abs_session_store: revoke principal tokens: %w", err)
		}
		return nil
	})
}

// TouchToken bumps last_seen_at for active-session bookkeeping.
// Errors are logged by the caller; we never gate a valid request on this.
func (s *ABSSessionStore) TouchToken(ctx context.Context, jti string) error {
	hash := absTokenHash(jti)
	s.touchOnce.Do(func() { s.touched = cache.NewTTLCache[struct{}]() })
	if _, seen := s.touched.Get(hash); seen {
		// last_seen_at was refreshed within the throttle window; skip the
		// per-request hot-row UPDATE.
		return nil
	}
	s.touched.Set(hash, struct{}{}, absTokenTouchThrottle)
	_, err := s.Pool.Exec(ctx, `
		UPDATE abs_sessions SET last_seen_at = now()
		WHERE token_hash = $1`, hash)
	if err != nil {
		return fmt.Errorf("abs_session_store: touch token: %w", err)
	}
	return nil
}

// ListSignIns implements abs.SignInStore: the principal's refresh tokens
// that are not revoked (rotation revokes the old one) or expired. A
// sign-in's access and refresh tokens are stored in one transaction, so
// they share created_at, which ties the request's access token to its
// sign-in; updatedAt is the latest use of either.
func (s *ABSSessionStore) ListSignIns(ctx context.Context, userID, profileID, currentJTI string) ([]abs.SignIn, error) {
	uid, err := strconv.Atoi(userID)
	if err != nil {
		return nil, fmt.Errorf("abs_session_store: invalid user id %q: %w", userID, err)
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT r.id, r.created_at,
		       GREATEST(r.last_seen_at, (SELECT MAX(a.last_seen_at) FROM abs_sessions a
		                                  WHERE a.user_id = r.user_id AND a.profile_id = r.profile_id
		                                    AND ((r.family_id IS NOT NULL AND a.family_id = r.family_id)
		                                      OR (r.family_id IS NULL AND a.created_at = r.created_at)))) AS used_at,
		       EXISTS (SELECT 1 FROM abs_sessions a
		                WHERE a.token_hash = $3 AND a.user_id = r.user_id AND a.profile_id = r.profile_id
		                  AND ((r.family_id IS NOT NULL AND a.family_id = r.family_id)
		                    OR (r.family_id IS NULL AND a.created_at = r.created_at))) AS current
		FROM abs_sessions r
		WHERE r.user_id = $1 AND r.profile_id = $2 AND r.token_type = 'refresh'
		  AND r.revoked_at IS NULL AND (r.expires_at IS NULL OR r.expires_at > now())
		  AND `+absLoginLiveSQL("r")+`
		ORDER BY used_at DESC, r.id DESC`, uid, profileID, absTokenHash(currentJTI))
	if err != nil {
		return nil, fmt.Errorf("abs_session_store: list sign-ins: %w", err)
	}
	defer rows.Close()
	var out []abs.SignIn
	for rows.Next() {
		var id int64
		var si abs.SignIn
		if err := rows.Scan(&id, &si.CreatedAt, &si.UpdatedAt, &si.Current); err != nil {
			return nil, fmt.Errorf("abs_session_store: scan sign-in: %w", err)
		}
		si.ID = strconv.FormatInt(id, 10)
		out = append(out, si)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("abs_session_store: list sign-ins: %w", err)
	}
	return out, nil
}

// EndSignIn implements abs.SignInStore: it revokes the live refresh token id
// of the principal and every access or rotated refresh token in its sign-in
// family.
func (s *ABSSessionStore) EndSignIn(ctx context.Context, userID, profileID, id string) (bool, error) {
	ended, _, err := s.EndSignInFamily(ctx, userID, profileID, id)
	return ended, err
}

// EndSignInFamily revokes the sign-in id and every token in its sign-in family
// atomically, serializing against concurrent refresh rotations by locking
// unrevoked family rows FOR UPDATE until none remain. Returns whether a live
// sign-in was ended and its family ID (if any).
func (s *ABSSessionStore) EndSignInFamily(ctx context.Context, userID, profileID, id string) (bool, string, error) {
	uid, err := strconv.Atoi(userID)
	if err != nil {
		return false, "", fmt.Errorf("abs_session_store: invalid user id %q: %w", userID, err)
	}
	rowID, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return false, "", fmt.Errorf("abs_session_store: invalid sign-in id %q: %w", id, err)
	}
	var (
		ended    bool
		familyID string
	)
	err = pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var (
			createdAt  time.Time
			expiresAt  *time.Time
			revokedAt  *time.Time
			replacedBy string
		)
		err := tx.QueryRow(ctx, `
			SELECT created_at, expires_at, revoked_at, COALESCE(replaced_by, ''), COALESCE(family_id, '')
			FROM abs_sessions
			WHERE id = $1 AND user_id = $2 AND profile_id = $3 AND token_type = 'refresh'
			FOR UPDATE`, rowID, uid, profileID).Scan(&createdAt, &expiresAt, &revokedAt, &replacedBy, &familyID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("abs_session_store: lock sign-in: %w", err)
		}
		// If the targeted row was already revoked without rotating, or expired
		// without a live successor in its family, there is no live sign-in.
		if revokedAt != nil && replacedBy == "" {
			return nil
		}
		if revokedAt == nil && expiresAt != nil && !expiresAt.After(time.Now()) {
			return nil
		}
		if familyID != "" {
			revoked, rerr := revokeFamilyLocked(ctx, tx, uid, profileID, familyID)
			if rerr != nil {
				return rerr
			}
			ended = revoked
			return nil
		}
		// Legacy pre-family_id row: follow any rotated successor chain while
		// locking and revoking rows sharing created_at for this principal.
		revoked, rerr := revokeLegacyChainLocked(ctx, tx, uid, profileID, createdAt, replacedBy)
		if rerr != nil {
			return rerr
		}
		ended = revoked
		return nil
	})
	return ended, familyID, err
}

// revokeFamilyLocked locks and revokes all unrevoked rows of (uid, profileID,
// familyID). Re-scanning until a pass revokes zero rows ensures that if a
// concurrent IssueTokens rotation committed right before we took our row locks
// and inserted a new successor in the same family, we revoke it too.
func revokeFamilyLocked(ctx context.Context, tx pgx.Tx, uid int, profileID, familyID string) (bool, error) {
	revokedAny := false
	for range 8 {
		rows, err := tx.Query(ctx, `
			SELECT id FROM abs_sessions
			WHERE user_id = $1 AND profile_id = $2 AND family_id = $3 AND revoked_at IS NULL
			ORDER BY id FOR UPDATE`, uid, profileID, familyID)
		if err != nil {
			return false, fmt.Errorf("abs_session_store: lock sign-in family: %w", err)
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return false, fmt.Errorf("abs_session_store: collect sign-in family: %w", err)
		}
		if len(ids) == 0 {
			break
		}
		tag, err := tx.Exec(ctx, `UPDATE abs_sessions SET revoked_at = now() WHERE id = ANY($1) AND revoked_at IS NULL`, ids)
		if err != nil {
			return false, fmt.Errorf("abs_session_store: revoke sign-in family: %w", err)
		}
		if tag.RowsAffected() > 0 {
			revokedAny = true
		}
	}
	return revokedAny, nil
}

func revokeLegacyChainLocked(ctx context.Context, tx pgx.Tx, uid int, profileID string, createdAt time.Time, nextJTI string) (bool, error) {
	tag, err := tx.Exec(ctx, `
		UPDATE abs_sessions SET revoked_at = now()
		WHERE user_id = $1 AND profile_id = $2 AND created_at = $3 AND revoked_at IS NULL`,
		uid, profileID, createdAt)
	if err != nil {
		return false, fmt.Errorf("abs_session_store: revoke legacy sign-in: %w", err)
	}
	revokedAny := tag.RowsAffected() > 0
	for range 16 {
		if nextJTI == "" {
			break
		}
		var (
			nextCreated time.Time
			successor   string
		)
		err := tx.QueryRow(ctx, `
			SELECT created_at, COALESCE(replaced_by, '') FROM abs_sessions
			WHERE token_hash = $1 AND user_id = $2 AND profile_id = $3
			FOR UPDATE`, absTokenHash(nextJTI), uid, profileID).Scan(&nextCreated, &successor)
		if errors.Is(err, pgx.ErrNoRows) {
			break
		}
		if err != nil {
			return false, fmt.Errorf("abs_session_store: follow rotated sign-in: %w", err)
		}
		tag, err := tx.Exec(ctx, `
			UPDATE abs_sessions SET revoked_at = now()
			WHERE user_id = $1 AND profile_id = $2 AND created_at = $3 AND revoked_at IS NULL`,
			uid, profileID, nextCreated)
		if err != nil {
			return false, fmt.Errorf("abs_session_store: revoke rotated sign-in: %w", err)
		}
		if tag.RowsAffected() > 0 {
			revokedAny = true
		}
		nextJTI = successor
	}
	return revokedAny, nil
}

// RevokeTokenFamilyByJTI revokes the presented JTI together with every token in
// its sign-in family (or rotated successor chain for legacy rows) without
// affecting other sign-ins on the same account/profile (used for demo logout).
func (s *ABSSessionStore) RevokeTokenFamilyByJTI(ctx context.Context, userID, profileID, jti string) (string, error) {
	uid, err := strconv.Atoi(userID)
	if err != nil {
		return "", fmt.Errorf("abs_session_store: invalid user id %q: %w", userID, err)
	}
	var familyID string
	err = pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var (
			createdAt  time.Time
			replacedBy string
		)
		err := tx.QueryRow(ctx, `
			SELECT created_at, COALESCE(replaced_by, ''), COALESCE(family_id, '')
			FROM abs_sessions
			WHERE token_hash = $1 AND user_id = $2 AND profile_id = $3
			FOR UPDATE`, absTokenHash(jti), uid, profileID).Scan(&createdAt, &replacedBy, &familyID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("abs_session_store: lock token family: %w", err)
		}
		if familyID != "" {
			_, err = revokeFamilyLocked(ctx, tx, uid, profileID, familyID)
			return err
		}
		_, err = revokeLegacyChainLocked(ctx, tx, uid, profileID, createdAt, replacedBy)
		return err
	})
	return familyID, err
}

// IsSignInFamilyActive reports whether sign-in familyID still has at least one
// unrevoked, unexpired token for (userID, profileID) and its login session is
// live.
func (s *ABSSessionStore) IsSignInFamilyActive(ctx context.Context, userID, profileID, familyID string) (bool, error) {
	uid, err := strconv.Atoi(userID)
	if err != nil {
		return false, fmt.Errorf("abs_session_store: invalid user id %q: %w", userID, err)
	}
	var active bool
	err = s.Pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM abs_sessions a
			WHERE a.user_id = $1 AND a.profile_id = $2 AND a.family_id = $3
			  AND a.revoked_at IS NULL AND (a.expires_at IS NULL OR a.expires_at > now())
			  AND `+absLoginLiveSQL("a")+`
		)`, uid, profileID, familyID).Scan(&active)
	if err != nil {
		return false, fmt.Errorf("abs_session_store: check family active: %w", err)
	}
	return active, nil
}

// IsAPIKeyActive reports whether API key keyID still exists in api_keys.
func (s *ABSSessionStore) IsAPIKeyActive(ctx context.Context, keyID int64) (bool, error) {
	var active bool
	err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM api_keys WHERE id = $1)`, keyID).Scan(&active)
	if err != nil {
		return false, fmt.Errorf("abs_session_store: check api key active: %w", err)
	}
	return active, nil
}

func absTokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
