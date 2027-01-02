package audiobooks

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// ABSAccountAdminStore implements abs.AdminStore over Silo's accounts, the
// abs_playback_sessions table, the catalog, and Silo's API keys.
type ABSAccountAdminStore struct {
	Pool   *pgxpool.Pool
	Stores userstore.UserStoreProvider
	// Keys and Users back the API key routes; nil Keys refuses them.
	Keys  *auth.APIKeyRepository
	Users *auth.UserRepository
}

var _ abs.AdminStore = (*ABSAccountAdminStore)(nil)

var errAPIKeysUnavailable = errors.New("abs_admin_store: api keys unavailable")

// adminAccountColumns are the columns scanAdminAccount reads. The primary
// profile is picked as an account API key picks it on this listener.
const adminAccountColumns = `u.id, u.username::text, COALESCE(u.email::text, ''), u.role = 'admin', u.is_owner, u.enabled, u.created_at,
	(SELECT id FROM user_profiles WHERE user_id = u.id ORDER BY is_primary DESC, created_at, id LIMIT 1),
	(SELECT MAX(last_seen_at) FROM abs_sessions WHERE user_id = u.id)`

const adminAccountColumnsNoProfiles = `u.id, u.username::text, COALESCE(u.email::text, ''), u.role = 'admin', u.is_owner, u.enabled, u.created_at,
	NULL::text,
	(SELECT MAX(last_seen_at) FROM abs_sessions WHERE user_id = u.id)`

func scanAdminAccount(row pgx.Row) (abs.AdminAccount, error) {
	var (
		acct    abs.AdminAccount
		id      int64
		profile *string
	)
	if err := row.Scan(&id, &acct.Username, &acct.Email, &acct.Admin, &acct.Owner, &acct.Enabled, &acct.CreatedAt, &profile, &acct.LastSeen); err != nil {
		return abs.AdminAccount{}, err
	}
	acct.ID = strconv.FormatInt(id, 10)
	if profile != nil {
		acct.PrimaryProfileID = *profile
	}
	// A reserved .invalid address is a placeholder for an account created
	// without one (RFC 2606), not an address.
	if strings.HasSuffix(strings.ToLower(acct.Email), ".invalid") {
		acct.Email = ""
	}
	return acct, nil
}

// ListAccounts implements abs.AdminStore.
func (s *ABSAccountAdminStore) ListAccounts(ctx context.Context) ([]abs.AdminAccount, error) {
	shared := storesUsePool(s.Stores, s.Pool)
	cols := adminAccountColumns
	if !shared {
		cols = adminAccountColumnsNoProfiles
	}
	rows, err := s.Pool.Query(ctx, `SELECT `+cols+` FROM users u ORDER BY u.created_at, u.id`)
	if err != nil {
		return nil, fmt.Errorf("abs_admin_store: list accounts: %w", err)
	}
	defer rows.Close()
	out := []abs.AdminAccount{}
	for rows.Next() {
		acct, err := scanAdminAccount(rows)
		if err != nil {
			return nil, fmt.Errorf("abs_admin_store: scan account: %w", err)
		}
		out = append(out, acct)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !shared {
		for i := range out {
			uid, ok := accountID(out[i].ID)
			if !ok {
				continue
			}
			pid, err := primaryProfileFromProvider(ctx, s.Stores, uid)
			if err != nil {
				return nil, fmt.Errorf("abs_admin_store: primary profile for %d: %w", uid, err)
			}
			out[i].PrimaryProfileID = pid
		}
	}
	return out, nil
}

// accountID parses an Audiobookshelf user ID; anything but a positive
// integer names no account.
func accountID(id string) (int, bool) {
	n, err := strconv.Atoi(id)
	return n, err == nil && n > 0 && strconv.Itoa(n) == id
}

// GetAccount implements abs.AdminStore.
func (s *ABSAccountAdminStore) GetAccount(ctx context.Context, userID string) (abs.AdminAccount, error) {
	uid, ok := accountID(userID)
	if !ok {
		return abs.AdminAccount{}, abs.ErrNotFound
	}
	shared := storesUsePool(s.Stores, s.Pool)
	cols := adminAccountColumns
	if !shared {
		cols = adminAccountColumnsNoProfiles
	}
	acct, err := scanAdminAccount(s.Pool.QueryRow(ctx, `SELECT `+cols+` FROM users u WHERE u.id = $1`, uid))
	if errors.Is(err, pgx.ErrNoRows) {
		return abs.AdminAccount{}, abs.ErrNotFound
	}
	if err != nil {
		return abs.AdminAccount{}, fmt.Errorf("abs_admin_store: get account: %w", err)
	}
	if !shared {
		pid, err := primaryProfileFromProvider(ctx, s.Stores, uid)
		if err != nil {
			return abs.AdminAccount{}, fmt.Errorf("abs_admin_store: primary profile for %d: %w", uid, err)
		}
		acct.PrimaryProfileID = pid
	}
	return acct, nil
}

// ListLibraryIDs implements abs.AdminStore.
func (s *ABSAccountAdminStore) ListLibraryIDs(ctx context.Context) ([]int, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id::int FROM media_folders ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("abs_admin_store: list libraries: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		return nil, fmt.Errorf("abs_admin_store: list libraries: %w", err)
	}
	return ids, nil
}

// ListAudiobookLibraryIDs returns every audiobook media folder ID regardless of
// whether the folder is currently enabled, so restricting a user never leaves
// disabled audiobook libraries preserved in AllowedLibraryIDs.
func (s *ABSAccountAdminStore) ListAudiobookLibraryIDs(ctx context.Context) ([]int, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id::int FROM media_folders WHERE type IN ('audiobooks', 'audiobook') ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("abs_admin_store: list audiobook libraries: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		return nil, fmt.Errorf("abs_admin_store: list audiobook libraries: %w", err)
	}
	return ids, nil
}

// OnlineAccounts implements abs.AdminStore: live access tokens used since
// since, per account.
func (s *ABSAccountAdminStore) OnlineAccounts(ctx context.Context, since time.Time) (map[string]int, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT user_id, COUNT(*)::int FROM abs_sessions a
		WHERE token_type = 'access' AND revoked_at IS NULL
		  AND (expires_at IS NULL OR expires_at > now()) AND last_seen_at >= $1
		  AND `+absLoginLiveSQL("a")+`
		GROUP BY user_id`, since)
	if err != nil {
		return nil, fmt.Errorf("abs_admin_store: online accounts: %w", err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var uid, n int
		if err := rows.Scan(&uid, &n); err != nil {
			return nil, fmt.Errorf("abs_admin_store: scan online account: %w", err)
		}
		out[strconv.Itoa(uid)] = n
	}
	return out, rows.Err()
}

// adminSessionSorts maps Audiobookshelf's session sort keys to columns of
// the session subquery in ListSessions.
var adminSessionSorts = map[string]string{
	"displayTitle":  "display_title",
	"duration":      "duration_seconds",
	"playMethod":    "play_method",
	"startTime":     "start_time_seconds",
	"currentTime":   "current_position_seconds",
	"timeListening": "time_listening_seconds",
	"updatedAt":     "last_sync_at",
	"createdAt":     "started_at",
}

// withExtra scans a row's leading columns into the caller's destinations
// and its trailing ones into extra.
type withExtra struct {
	pgx.Row
	extra []any
}

func (r withExtra) Scan(dest ...any) error { return r.Row.Scan(append(dest, r.extra...)...) }

// adminSessionsFrom is the session subquery the admin listings read: every
// session row with its account's username and its book's title.
const adminSessionsFrom = ` FROM (
		SELECT s.*, u.username::text AS username, COALESCE(mi.title, '') AS display_title
		FROM abs_playback_sessions s
		JOIN users u ON u.id = s.user_id
		LEFT JOIN media_items mi ON mi.content_id = s.content_id
	) s`

func collectAdminSessions(rows pgx.Rows) ([]abs.AdminSession, error) {
	defer rows.Close()
	out := []abs.AdminSession{}
	for rows.Next() {
		var sess abs.AdminSession
		var err error
		sess.ABSPlaybackSession, err = scanSession(withExtra{Row: rows, extra: []any{&sess.Username}})
		if err != nil {
			return nil, fmt.Errorf("abs_admin_store: scan session: %w", err)
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

// ListSessions implements abs.AdminStore. Like Audiobookshelf, which keeps
// no session without listening, it lists sessions with listening time.
func (s *ABSAccountAdminStore) ListSessions(ctx context.Context, q abs.AdminSessionQuery) ([]abs.AdminSession, int, error) {
	var user *int
	if q.UserID != "" {
		uid, ok := accountID(q.UserID)
		if !ok {
			return []abs.AdminSession{}, 0, nil
		}
		user = &uid
	}
	where := ` WHERE s.time_listening_seconds > 0 AND ($1::int IS NULL OR s.user_id = $1)`
	args := []any{user}
	var total int
	if err := s.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM abs_playback_sessions s`+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("abs_admin_store: count sessions: %w", err)
	}
	col, ok := adminSessionSorts[q.Sort]
	if !ok {
		col = adminSessionSorts["updatedAt"]
	}
	dir := " ASC"
	if q.Desc {
		dir = " DESC"
	}
	page := ` ORDER BY ` + col + dir + `, id` + dir
	if q.Limit > 0 {
		page += ` LIMIT $2 OFFSET $3`
		args = append(args, q.Limit, max(q.Offset, 0))
	}
	rows, err := s.Pool.Query(ctx, `SELECT `+sessionColumns+`, username`+adminSessionsFrom+where+page, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("abs_admin_store: list sessions: %w", err)
	}
	out, err := collectAdminSessions(rows)
	return out, total, err
}

// openSessionMaxIdle is how long an open /play session may go without a
// sync and still count as open; Audiobookshelf closes stale sessions after
// it.
const openSessionMaxIdle = 36 * time.Hour

// ListOpenSessions implements abs.AdminStore: the /play sessions still
// open, not idle past openSessionMaxIdle, most recently started first.
func (s *ABSAccountAdminStore) ListOpenSessions(ctx context.Context) ([]abs.AdminSession, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+sessionColumns+`, username`+adminSessionsFrom+`
		WHERE s.closed_at IS NULL AND s.client_session_id IS NULL AND s.last_sync_at > $1
		ORDER BY s.started_at DESC, s.id`, time.Now().Add(-openSessionMaxIdle))
	if err != nil {
		return nil, fmt.Errorf("abs_admin_store: list open sessions: %w", err)
	}
	return collectAdminSessions(rows)
}

// DeleteSessions implements abs.AdminStore. It deletes the session records
// only; the books and their files are untouched.
func (s *ABSAccountAdminStore) DeleteSessions(ctx context.Context, ids []string) ([]abs.ABSPlaybackSession, error) {
	rows, err := s.Pool.Query(ctx, `DELETE FROM abs_playback_sessions WHERE id = ANY($1::text[]) RETURNING `+sessionColumns, ids)
	if err != nil {
		return nil, fmt.Errorf("abs_admin_store: delete sessions: %w", err)
	}
	defer rows.Close()
	out := []abs.ABSPlaybackSession{}
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return nil, fmt.Errorf("abs_admin_store: scan deleted session: %w", err)
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

// ServerStats implements abs.AdminStore: every audiobook and its files that
// are present.
func (s *ABSAccountAdminStore) ServerStats(ctx context.Context) (abs.ServerStats, error) {
	var st abs.ServerStats
	err := s.Pool.QueryRow(ctx, `
		SELECT (SELECT COUNT(*) FROM media_items WHERE type = 'audiobook')::int,
		       COALESCE(SUM(mf.file_size), 0)::bigint, COUNT(mf.id)::int
		FROM media_files mf JOIN media_items mi ON mi.content_id = mf.content_id
		WHERE mi.type = 'audiobook' AND mf.missing_since IS NULL`).Scan(&st.NumItems, &st.TotalSize, &st.NumAudioFiles)
	if err != nil {
		return abs.ServerStats{}, fmt.Errorf("abs_admin_store: server stats: %w", err)
	}
	return st, nil
}

// YearStats implements abs.AdminStore. A book counts as added when its
// catalog entry was created; its size and duration are those of its present
// files.
func (s *ABSAccountAdminStore) YearStats(ctx context.Context, from, before time.Time) (abs.YearStats, error) {
	st := abs.YearStats{Listening: map[string]float64{}, BooksAddedWithCovers: []string{}}
	rows, err := s.Pool.Query(ctx, `
		SELECT content_id, COUNT(*)::int, SUM(time_listening_seconds)::float8
		FROM abs_playback_sessions
		WHERE time_listening_seconds > 0 AND started_at >= $1 AND started_at < $2
		GROUP BY content_id`, from, before)
	if err != nil {
		return st, fmt.Errorf("abs_admin_store: year listening: %w", err)
	}
	for rows.Next() {
		var (
			id      string
			n       int
			seconds float64
		)
		if err := rows.Scan(&id, &n, &seconds); err != nil {
			rows.Close()
			return st, fmt.Errorf("abs_admin_store: scan year listening: %w", err)
		}
		st.NumListeningSessions += n
		st.TotalListeningTime += seconds
		st.Listening[id] = seconds
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return st, fmt.Errorf("abs_admin_store: year listening: %w", err)
	}

	err = s.Pool.QueryRow(ctx, `
		WITH books AS MATERIALIZED (
			SELECT mi.content_id, mi.created_at, COALESCE(mi.poster_path, '') <> '' AS has_cover,
			       COALESCE((SELECT SUM(mf.file_size) FROM media_files mf
			                 WHERE mf.content_id = mi.content_id AND mf.missing_since IS NULL), 0)::bigint AS size,
			       COALESCE((SELECT SUM(fs.duration_seconds) FROM audiobook_item_file_stats fs
			                 WHERE fs.content_id = mi.content_id), 0)::float8 AS duration
			FROM media_items mi
			WHERE mi.type = 'audiobook' AND mi.created_at < $2
		)
		SELECT COUNT(*) FILTER (WHERE created_at >= $1)::int,
		       COALESCE(SUM(size) FILTER (WHERE created_at >= $1), 0)::bigint,
		       COALESCE(SUM(duration) FILTER (WHERE created_at >= $1), 0)::float8,
		       COUNT(*)::int, COALESCE(SUM(size), 0)::bigint, COALESCE(SUM(duration), 0)::float8,
		       COALESCE((SELECT array_agg(content_id) FROM (
		           SELECT content_id FROM books WHERE created_at >= $1 AND has_cover ORDER BY random() LIMIT 25) c), '{}'),
		       (SELECT COUNT(DISTINCT p.id) FROM people p
		        JOIN item_people ip ON ip.person_id = p.id AND ip.kind = $3
		        JOIN media_items mi ON mi.content_id = ip.content_id AND mi.type = 'audiobook'
		        WHERE p.created_at >= $1 AND p.created_at < $2)::int
		FROM books`, from, before, int(models.PersonKindAuthor)).Scan(
		&st.BooksAdded, &st.BooksAddedSize, &st.BooksAddedDuration,
		&st.TotalBooks, &st.TotalBooksSize, &st.TotalBooksDuration,
		&st.BooksAddedWithCovers, &st.AuthorsAdded)
	if err != nil {
		return st, fmt.Errorf("abs_admin_store: year additions: %w", err)
	}
	return st, nil
}

// adminKeyColumns are the columns scanAdminKey reads. A key is usable here
// when it is an unscoped account key of an enabled account, the keys
// ABSAPIKeyAuthenticator accepts.
const adminKeyColumns = `k.id, k.label, k.user_id, u.username::text, u.role = 'admin', u.is_owner,
	COALESCE(cardinality(k.scopes), 0) = 0 AND COALESCE(k.profile_id, '') = '' AND u.enabled,
	k.created_at, k.last_used_at`

func scanAdminKey(row pgx.Row) (abs.AdminAPIKey, error) {
	var (
		key      abs.AdminAPIKey
		id       int64
		userID   int
		lastUsed *time.Time
	)
	if err := row.Scan(&id, &key.Name, &userID, &key.Username, &key.UserAdmin, &key.UserOwner, &key.Usable, &key.CreatedAt, &lastUsed); err != nil {
		return abs.AdminAPIKey{}, err
	}
	key.ID = strconv.FormatInt(id, 10)
	key.UserID = strconv.Itoa(userID)
	key.LastUsedAt = lastUsed
	return key, nil
}

// ListAPIKeys implements abs.AdminStore, oldest first as Audiobookshelf
// lists its keys.
func (s *ABSAccountAdminStore) ListAPIKeys(ctx context.Context) ([]abs.AdminAPIKey, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+adminKeyColumns+` FROM api_keys k JOIN users u ON u.id = k.user_id ORDER BY k.created_at, k.id`)
	if err != nil {
		return nil, fmt.Errorf("abs_admin_store: list api keys: %w", err)
	}
	defer rows.Close()
	out := []abs.AdminAPIKey{}
	for rows.Next() {
		key, err := scanAdminKey(rows)
		if err != nil {
			return nil, fmt.Errorf("abs_admin_store: scan api key: %w", err)
		}
		out = append(out, key)
	}
	return out, rows.Err()
}

// GetAPIKey implements abs.AdminStore.
func (s *ABSAccountAdminStore) GetAPIKey(ctx context.Context, id string) (abs.AdminAPIKey, error) {
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || n <= 0 {
		return abs.AdminAPIKey{}, abs.ErrNotFound
	}
	key, err := scanAdminKey(s.Pool.QueryRow(ctx, `SELECT `+adminKeyColumns+` FROM api_keys k JOIN users u ON u.id = k.user_id WHERE k.id = $1`, n))
	if errors.Is(err, pgx.ErrNoRows) {
		return abs.AdminAPIKey{}, abs.ErrNotFound
	}
	if err != nil {
		return abs.AdminAPIKey{}, fmt.Errorf("abs_admin_store: get api key: %w", err)
	}
	return key, nil
}

// ownerRefusal reports whether err is a refusal under Silo's Owner rules.
func ownerRefusal(err error) bool {
	return errors.Is(err, auth.ErrOwnerProtected) || errors.Is(err, auth.ErrAdminProtected) ||
		errors.Is(err, auth.ErrOwnerStanding) || errors.Is(err, auth.ErrSelfStanding) ||
		errors.Is(err, auth.ErrAdminPolicyProtected)
}

// CreateAPIKey implements abs.AdminStore. The key is an unscoped account
// key, the kind this listener accepts, minted under the Owner rules in the
// transaction that stores it.
func (s *ABSAccountAdminStore) CreateAPIKey(ctx context.Context, actorID, userID, name string) (abs.AdminAPIKey, string, error) {
	if s.Keys == nil {
		return abs.AdminAPIKey{}, "", errAPIKeysUnavailable
	}
	actor, ok := accountID(actorID)
	target, ok2 := accountID(userID)
	if !ok || !ok2 {
		return abs.AdminAPIKey{}, "", abs.ErrNotFound
	}
	if jti, keyID, ok := abs.RequestCredential(ctx); ok {
		ctx = auth.WithCredentialCheck(ctx, absCredentialLive(jti, keyID))
	}
	created, err := s.Keys.CreateAsActor(ctx, actor, target, name, nil)
	if ownerRefusal(err) {
		return abs.AdminAPIKey{}, "", abs.ErrAdminForbidden
	}
	if errors.Is(err, auth.ErrSessionRevoked) {
		return abs.AdminAPIKey{}, "", abs.ErrCallerSignedOut
	}
	if err != nil {
		return abs.AdminAPIKey{}, "", fmt.Errorf("abs_admin_store: create api key: %w", err)
	}
	key, err := s.GetAPIKey(ctx, strconv.FormatInt(created.ID, 10))
	if err != nil {
		return abs.AdminAPIKey{}, "", err
	}
	return key, created.Key, nil
}

// DeleteAPIKey implements abs.AdminStore under the Owner rules native key
// administration applies, atomically inside one transaction with the caller's
// credential rechecked.
func (s *ABSAccountAdminStore) DeleteAPIKey(ctx context.Context, actorID, id string) error {
	if s.Keys == nil {
		return errAPIKeysUnavailable
	}
	actor, ok := accountID(actorID)
	if !ok {
		return abs.ErrAdminForbidden
	}
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || n <= 0 || strconv.FormatInt(n, 10) != id {
		return abs.ErrNotFound
	}
	if jti, keyID, ok := abs.RequestCredential(ctx); ok {
		ctx = auth.WithCredentialCheck(ctx, absCredentialLive(jti, keyID))
	}
	err = s.Keys.DeleteAsActor(ctx, actor, n)
	if ownerRefusal(err) {
		return abs.ErrAdminForbidden
	}
	if errors.Is(err, auth.ErrSessionRevoked) {
		return abs.ErrCallerSignedOut
	}
	if errors.Is(err, auth.ErrAPIKeyNotFound) {
		return abs.ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("abs_admin_store: delete api key: %w", err)
	}
	return nil
}

// absCredentialLive is the check (auth.WithCredentialCheck) that refuses a
// key request whose own Audiobookshelf sign-in, its access token jti or the
// API key keyID it used, was revoked after the request authenticated, as
// native key minting does for its session or key. It runs in the minting
// transaction: a sign-out everywhere locks the account's row before it
// revokes, and the key row, or the token's login session and then the token
// row, is locked here too, so ending just that one waits for the change. A
// token with no known login session (absLoginIDSQL) is judged by its own row.
func absCredentialLive(jti string, keyID int64) func(context.Context, pgx.Tx) error {
	return func(ctx context.Context, tx pgx.Tx) error {
		var live bool
		var err error
		if keyID == 0 {
			var login *string
			err = tx.QueryRow(ctx, `SELECT `+absLoginIDSQL("a")+` FROM abs_sessions a WHERE a.token_hash = $1`,
				absTokenHash(jti)).Scan(&login)
			if errors.Is(err, pgx.ErrNoRows) {
				return auth.ErrSessionRevoked
			}
			if err != nil {
				return fmt.Errorf("abs_admin_store: find the request's login session: %w", err)
			}
			if login != nil {
				if err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM auth_sessions
					WHERE id = $1 AND revoked_at IS NULL AND expires_at > clock_timestamp() FOR SHARE)`, *login).Scan(&live); err != nil {
					return fmt.Errorf("abs_admin_store: check the request's login session: %w", err)
				}
				if !live {
					return auth.ErrSessionRevoked
				}
			}
		}
		if keyID != 0 {
			err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM api_keys WHERE id = $1 FOR KEY SHARE)`, keyID).Scan(&live)
		} else {
			err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM abs_sessions WHERE token_hash = $1 AND revoked_at IS NULL FOR SHARE)`,
				absTokenHash(jti)).Scan(&live)
		}
		if err != nil {
			return fmt.Errorf("abs_admin_store: check the request's sign-in: %w", err)
		}
		if !live {
			return auth.ErrSessionRevoked
		}
		return nil
	}
}
