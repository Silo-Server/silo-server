package jellycompat

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/watchsync"
)

// compatCacheRevalidationInterval bounds how long one process may retain an
// active routing view after another process terminalizes the durable row. It
// also keeps two-second HLS segment requests on the in-memory hot path instead
// of adding a Postgres round trip to every segment.
const compatCacheRevalidationInterval = 5 * time.Second

const compatValidationCacheLimit = 16_384

type pendingCompatPlaybackUpdate struct {
	sequence    uint64
	compatToken string
	apply       func(*PlaybackSession) error
}

// compatUpdateRejectedError reports that an Update callback rejected the
// DB-authoritative row, typically because another replica committed first. It
// carries that row, with this process's still-pending updates applied, so the
// cache can be brought back in line with it.
type compatUpdateRejectedError struct {
	current *PlaybackSession
	err     error
}

func (e *compatUpdateRejectedError) Error() string { return e.err.Error() }
func (e *compatUpdateRejectedError) Unwrap() error { return e.err }

type compatCacheGeneration struct {
	epoch           uint64
	value           uint64
	retiredUpstream string
	evicted         bool // expiry removed this copy without necessarily ending the play
}

var (
	_ CompatPlaybackStore = (*PlaybackSessionStore)(nil)
	_ CompatPlaybackStore = (*DurableCompatPlaybackStore)(nil)
)

var jsonNULCodePoint = []byte(`\u0000`)

const (
	negotiatedSessionLegacyAdvisoryLockQuery = `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`
	negotiatedSessionAdvisoryLockQuery       = `SELECT pg_advisory_xact_lock($1::bigint)`
)

// negotiatedSessionAdvisoryLockKey maps one negotiation scope into Postgres's
// signed 64-bit advisory-lock key space without sending any client-derived text
// to the versioned lock query. PostgreSQL text parameters reject NUL; deriving
// a fixed-width key locally lets a later release retire the legacy text lock
// after this release has bridged rolling upgrades.
//
// Length framing keeps component boundaries unambiguous even when a value
// itself contains a NUL or another delimiter. SHA-256 distributes keys before
// truncation to PostgreSQL's 64-bit bigint advisory-lock namespace. A collision
// only serializes unrelated negotiations because the subsequent DELETE remains
// scoped by exact values.
func negotiatedSessionAdvisoryLockKey(compatToken, clientDeviceID, routeItemID string) int64 {
	const domain = "silo:jellycompat:negotiated-session:v1"
	framed := make([]byte, 0, len(domain)+3*8+len(compatToken)+len(clientDeviceID)+len(routeItemID))
	framed = append(framed, domain...)
	for _, component := range [...]string{compatToken, clientDeviceID, routeItemID} {
		framed = binary.BigEndian.AppendUint64(framed, uint64(len(component)))
		framed = append(framed, component...)
	}
	digest := sha256.Sum256(framed)
	return int64(binary.BigEndian.Uint64(digest[:8]))
}

type negotiatedSessionAdvisoryLockExecutor interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

func acquireNegotiatedSessionAdvisoryLock(
	ctx context.Context,
	executor negotiatedSessionAdvisoryLockExecutor,
	compatToken, clientDeviceID, routeItemID string,
) error {
	// Current-main processes know only the legacy text-derived key. Taking it
	// first preserves mutual exclusion during a rolling upgrade; every upgraded
	// process then takes the versioned bigint key in the same order. Once this
	// bridge has shipped for a full release, a later release can remove the
	// legacy acquisition while still coordinating with bridged processes.
	// A route that names a media source carries its id dashed from older
	// processes and compact from newer ones; both lock on the dashed spelling.
	routeItemID = canonicalCompatID(routeItemID)
	legacyScope := negotiatedPlaybackScope(compatToken, clientDeviceID, routeItemID)
	if _, err := executor.Exec(ctx, negotiatedSessionLegacyAdvisoryLockQuery, legacyScope); err != nil {
		return fmt.Errorf("acquiring legacy negotiated playback session advisory lock: %w", err)
	}

	lockKey := negotiatedSessionAdvisoryLockKey(compatToken, clientDeviceID, routeItemID)
	if _, err := executor.Exec(ctx, negotiatedSessionAdvisoryLockQuery, lockKey); err != nil {
		return fmt.Errorf("acquiring versioned negotiated playback session advisory lock: %w", err)
	}
	return nil
}

// marshalPlaybackSession removes NUL code points from every nested string in
// the JSON document. PostgreSQL JSONB rejects U+0000 even when Go's encoder
// represents it as \u0000. Escaped literal text (\\u0000) remains unchanged.
func marshalPlaybackSession(session PlaybackSession) ([]byte, error) {
	data, err := json.Marshal(session)
	if err != nil {
		return nil, err
	}
	cleaned := make([]byte, 0, len(data))
	for i := 0; i < len(data); i++ {
		if data[i] != '\\' {
			cleaned = append(cleaned, data[i])
			continue
		}
		if i+1 < len(data) && data[i+1] == '\\' {
			cleaned = append(cleaned, data[i], data[i+1])
			i++
			continue
		}
		if i+len(jsonNULCodePoint) <= len(data) && bytes.Equal(data[i:i+len(jsonNULCodePoint)], jsonNULCodePoint) {
			i += len(jsonNULCodePoint) - 1
			continue
		}
		cleaned = append(cleaned, data[i])
	}
	return cleaned, nil
}

// DurableCompatPlaybackStore is a CompatPlaybackStore that persists compat
// playback sessions to Postgres so the PlaySessionId -> upstream-session mapping
// (and the negotiated media sources) survives a server restart. The in-memory
// store remains a write-through working set. Active routing periodically
// revalidates durable rows so cross-process terminal transitions invalidate a
// stale cache within a bounded window without putting Postgres on every segment
// request's hot path.
type DurableCompatPlaybackStore struct {
	mem  *PlaybackSessionStore
	pool *pgxpool.Pool
	ttl  time.Duration
	now  func() time.Time

	validationMu          sync.Mutex
	validatedIDs          map[string]time.Time
	validatedTokens       map[string]time.Time
	unpersistedIDs        map[string]struct{}
	pendingUpdateMu       sync.Mutex
	pendingUpdateSequence uint64
	pendingUpdates        map[string][]pendingCompatPlaybackUpdate
	pendingCursorMu       sync.Mutex
	pendingCursor         string

	// cacheMutationMu lets unrelated writes proceed concurrently while durable
	// read snapshots take an exclusive lock only for their in-memory apply step.
	// Per-ID/token generations discard snapshots that overlapped a mutation in
	// the same routing scope.
	cacheMutationMu  sync.RWMutex
	sessionMutations [256]sync.Mutex
	generationMu     sync.Mutex
	generationEpoch  uint64
	idGenerations    map[string]compatCacheGeneration
	tokenGenerations map[string]compatCacheGeneration
}

// NewDurableCompatPlaybackStore returns a Postgres-backed compat store. pool must
// be non-nil (callers fall back to the in-memory store when there is no DB).
func NewDurableCompatPlaybackStore(pool *pgxpool.Pool, ttl time.Duration, now func() time.Time) *DurableCompatPlaybackStore {
	if now == nil {
		now = time.Now
	}
	mem := NewPlaybackSessionStore(ttl, now)
	return &DurableCompatPlaybackStore{
		mem:  mem,
		pool: pool,
		// Rows expire with the lifetime the cache resolved, including its
		// default for a non-positive ttl.
		ttl:              mem.ttl,
		now:              now,
		validatedIDs:     make(map[string]time.Time),
		validatedTokens:  make(map[string]time.Time),
		unpersistedIDs:   make(map[string]struct{}),
		pendingUpdates:   make(map[string][]pendingCompatPlaybackUpdate),
		idGenerations:    make(map[string]compatCacheGeneration),
		tokenGenerations: make(map[string]compatCacheGeneration),
	}
}

// Put writes through to both the cache and Postgres. putNormalized returns the
// stored copy carrying the timestamps the cache just assigned (CreatedAt /
// UpdatedAt / ExpiresAt), so the persisted row matches the cache without a second
// Get (extra lock + full struct copy) to recover them.
//
// The DB upsert is intentionally kept synchronous: restart resilience depends on
// the just-negotiated session being durable before the client's next request
// (which may arrive after a restart), and the codebase relies on read-your-write
// across a fresh instance. The upsert itself is still best-effort (a DB failure
// is logged, not propagated); the cache holds the authoritative in-process state.
func (d *DurableCompatPlaybackStore) Put(session PlaybackSession) {
	if d.pool == nil {
		d.mem.Put(session)
		return
	}
	unlockSession := d.lockSessionMutation(session.ID)
	defer unlockSession()
	d.cacheMutationMu.RLock()
	stored := d.mem.putNormalized(session)
	defer d.finishCacheMutation(stored.ID, stored.CompatToken)
	d.markIDValidated(stored.ID)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := d.upsert(ctx, stored); err != nil {
		d.markUnpersisted(stored.ID)
	} else {
		d.clearUnpersisted(stored.ID)
	}
}

// PutNegotiated persists a new PlaybackInfo session while removing older,
// unstarted negotiations for the same compat token, client device, and item.
// The advisory transaction lock makes the replacement atomic across Silo
// processes; the in-memory mutation is likewise atomic for the local process.
//
// Unlike Put, a failed write is returned and the negotiation is dropped from
// the cache: nothing has used its PlaySessionId yet, and an ID only this
// process could resolve would fail on every other replica. The cached
// negotiations it displaced are restored.
func (d *DurableCompatPlaybackStore) PutNegotiated(session PlaybackSession) error {
	if d.pool == nil {
		return d.mem.PutNegotiated(session)
	}

	scope := negotiatedPlaybackScope(session.CompatToken, session.ClientDeviceID, session.RouteItemID)
	unlockSession := d.lockSessionMutation(scope)
	defer unlockSession()
	d.cacheMutationMu.RLock()
	stored, displaced := d.mem.putNegotiatedNormalized(session)
	defer d.finishCacheMutation(stored.ID, stored.CompatToken)
	d.markIDValidated(stored.ID)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	durablyRemoved, err := d.replaceUnstartedNegotiation(ctx, stored)
	d.clearUnpersisted(stored.ID)
	if err != nil {
		slog.WarnContext(ctx, "persist negotiated compat playback session failed",
			"component", "jellycompat",
			"error", err,
			"play_session_id", playSessionFingerprint(stored.ID),
		)
		// The transaction rolled back, so the displaced negotiations are still
		// durable and the client may hold their URLs: put them back in the
		// cache with their bookkeeping untouched.
		d.mem.undoNegotiated(stored.ID, displaced)
		for _, s := range displaced {
			d.bumpCacheGenerations(s.ID, "")
		}
		d.invalidateValidation("", stored.CompatToken)
		return err
	}

	removed := make(map[string]struct{}, len(displaced)+len(durablyRemoved))
	for _, s := range displaced {
		removed[s.ID] = struct{}{}
	}
	for _, id := range durablyRemoved {
		removed[id] = struct{}{}
	}
	for id := range removed {
		d.invalidateValidation(id, "")
		d.clearUnpersisted(id)
		d.clearPendingUpdates(id)
		d.bumpCacheGenerations(id, "")
	}
	d.invalidateValidation("", stored.CompatToken)
	return nil
}

func (d *DurableCompatPlaybackStore) replaceUnstartedNegotiation(
	ctx context.Context,
	session PlaybackSession,
) ([]string, error) {
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var removed []string
	if session.CompatToken != "" && session.ClientDeviceID != "" && session.RouteItemID != "" {
		if err := acquireNegotiatedSessionAdvisoryLock(
			ctx, tx, session.CompatToken, session.ClientDeviceID, session.RouteItemID,
		); err != nil {
			return nil, err
		}
		rows, err := tx.Query(ctx, `
			DELETE FROM jellycompat_playback_sessions
			WHERE id <> $1
				AND compat_token = $2
				AND data->>'ClientDeviceID' = $3
				AND data->>'RouteItemID' = ANY($4::text[])
				AND COALESCE(data->>'NegotiationVariant', '') = $6
				AND COALESCE(data->>'UpstreamSessionID', '') = ''
				AND COALESCE((data->>'Terminal')::boolean, false) = false
				AND expires_at > $5
			RETURNING id
		`, session.ID, session.CompatToken, session.ClientDeviceID, compatIDSpellings(session.RouteItemID), d.now(), session.NegotiationVariant)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			removed = append(removed, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}

	data, err := marshalPlaybackSession(session)
	if err != nil {
		return nil, err
	}
	expiresAt := session.ExpiresAt
	if expiresAt.IsZero() {
		expiresAt = d.now().Add(d.ttl)
	}
	if _, err := tx.Exec(
		ctx, upsertSessionQuery,
		session.ID, session.CompatToken, session.UserID, data, expiresAt,
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return removed, nil
}

func negotiatedPlaybackScope(compatToken, clientDeviceID, routeItemID string) string {
	compatToken = stripCompatNUL(compatToken)
	clientDeviceID = stripCompatNUL(clientDeviceID)
	routeItemID = stripCompatNUL(routeItemID)
	return fmt.Sprintf(
		"negotiated|%d:%s|%d:%s|%d:%s",
		len(compatToken), compatToken,
		len(clientDeviceID), clientDeviceID,
		len(routeItemID), routeItemID,
	)
}

// Get periodically revalidates the durable row before returning an active
// session. Query failures preserve a still-valid cache entry: a temporary DB
// outage must not interrupt an already-playing stream.
func (d *DurableCompatPlaybackStore) Get(id string) (*PlaybackSession, bool) {
	session, ok, _ := d.Lookup(id)
	return session, ok
}

// Lookup is Get that reports a failed durable read when no cached copy can
// stand in for the row, so a PlaySessionId grant can answer a retryable error
// instead of treating an unreadable session as absent.
func (d *DurableCompatPlaybackStore) Lookup(id string) (*PlaybackSession, bool, error) {
	return d.lookup(id, true)
}

func (d *DurableCompatPlaybackStore) lookup(id string, retryEviction bool) (*PlaybackSession, bool, error) {
	if d.pool == nil {
		return d.mem.Lookup(id)
	}
	cached, cachedOK := d.mem.Get(id)
	if cachedOK && cached.UpstreamSessionID != "" && !d.shouldRevalidateID(id) {
		return cached, cachedOK, nil
	}
	if !cachedOK {
		// Cold callers must load (or share a future single-flight); another
		// request reserving the throttle window is not proof the row is absent.
		_ = d.shouldRevalidateID(id)
	}
	generation := d.idGenerationSnapshot(id)
	s, ok, err := d.load(id)
	if err != nil {
		if current, found := d.mem.Get(id); found {
			return current, true, nil
		}
		return nil, false, err
	}
	d.cacheMutationMu.Lock()
	if current := d.idGenerationSnapshot(id); generation != current {
		d.invalidateValidation(id, "")
		// The snapshot could predate the handoff. Retry only an expiry
		// eviction, never a stop or deletion.
		if retryEviction && current.evicted {
			d.cacheMutationMu.Unlock()
			return d.lookup(id, false)
		}
		defer d.cacheMutationMu.Unlock()
		return d.mem.Lookup(id)
	}
	defer d.cacheMutationMu.Unlock()
	if ok && s.Terminal {
		if d.hasPendingStopForMarker(s) {
			return nil, false, nil
		}
		d.clearPendingUpdates(id)
	} else if ok && d.hasPendingUpdates(id) {
		if current, currentOK := d.mem.Get(id); currentOK {
			return current, true, nil
		}
	}
	if ok && !s.Terminal {
		if local, localOK := d.mem.GetFinalizable(id, s.CompatToken); localOK && local.Terminal {
			return nil, false, nil
		}
	}
	if !ok {
		compatToken := d.mem.compatTokenForID(id)
		if current, currentOK := d.mem.GetFinalizable(id, compatToken); currentOK && d.repairUnpersisted(current) {
			return d.mem.Lookup(id)
		}
		d.clearUnpersisted(id)
		d.clearPendingUpdates(id)
		d.mem.Delete(id)
		if cachedOK || compatToken != "" {
			d.bumpCacheGenerations(id, "")
		}
		return nil, false, nil
	}
	d.clearUnpersisted(id)
	d.mem.Put(*s)
	d.bumpCacheGenerations(id, s.CompatToken)
	return d.mem.Lookup(id)
}

// Delete removes the session from both the cache and Postgres.
func (d *DurableCompatPlaybackStore) Delete(id string) {
	if d.pool == nil {
		d.mem.Delete(id)
		return
	}
	unlockSession := d.lockSessionMutation(id)
	defer unlockSession()
	d.cacheMutationMu.RLock()
	compatToken := d.mem.compatTokenForID(id)
	defer d.finishCacheMutation(id, compatToken)
	d.invalidateValidation(id, compatToken)
	d.clearUnpersisted(id)
	d.clearPendingUpdates(id)
	d.mem.Delete(id)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := d.pool.Exec(ctx, `DELETE FROM jellycompat_playback_sessions WHERE id = $1`, id); err != nil {
		slog.Warn("delete compat playback session failed", "error", err, "play_session_id", playSessionFingerprint(id))
	}
}

// hideOwnedPlayLocked marks a cached play before any database I/O. If
// expiry evicted the old binding after stop resolution, recover the owner's
// current play under the session mutation lock. Never cache it as routable.
func (d *DurableCompatPlaybackStore) hideOwnedPlayLocked(id, compatToken string) error {
	if d.mem.compatTokenForID(id) != "" {
		return d.mem.HideFromRouting(id, compatToken)
	}
	if compatToken == "" {
		return ErrSessionNotFound
	}
	play, ok, err := d.load(id)
	if err != nil {
		return err
	}
	if !ok || play.CompatToken != compatToken {
		return ErrSessionNotFound
	}
	play.Terminal = true
	d.mem.Put(*play)
	return nil
}

// HideFromRouting hides a caller-owned play locally and in Postgres.
func (d *DurableCompatPlaybackStore) HideFromRouting(id, compatToken string) error {
	if d.pool == nil {
		return d.mem.HideFromRouting(id, compatToken)
	}
	unlockSession := d.lockSessionMutation(id)
	defer unlockSession()
	d.cacheMutationMu.RLock()
	defer d.finishCacheMutation(id, compatToken)
	if err := d.hideOwnedPlayLocked(id, compatToken); err != nil {
		return err
	}
	d.clearPendingUpdates(id)
	if d.isUnpersisted(id) {
		cached, ok := d.mem.GetFinalizable(id, compatToken)
		if !ok {
			return ErrSessionNotFound
		}
		inserted, err := d.insertIfAbsent(cached)
		if err != nil {
			return err
		}
		d.clearUnpersisted(id)
		if inserted {
			return nil
		}
		// A row appeared after the failed Put. Fall through and terminalize that
		// durable row rather than leaving another process able to route it.
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	tag, err := d.pool.Exec(ctx, `
		UPDATE jellycompat_playback_sessions
		SET data = jsonb_set(data, '{Terminal}', 'true'::jsonb, true)
		WHERE id = $1 AND compat_token = $2 AND expires_at > $3
	`, id, compatToken, d.now())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrSessionNotFound
	}
	return nil
}

// RetireUpstreamSession lets the row decide. One statement (retireUpstreamRows)
// retires it only while it still names this upstream session and a stream
// the server produces, and nothing else here writes a row as retired. A play
// another server has moved to direct play or to a new upstream session is
// therefore left alone, whatever this process's cached copy says. A server
// that still routes the play reads the terminal row at its next revalidation
// that succeeds; it tries one every compatCacheRevalidationInterval.
//
// This process's cached copy is used in three cases:
//   - The statement matched nothing and the copy owes the row earlier writes,
//     which may include this upstream session. They go through Update, which
//     replays the ones that still apply and leaves the copy holding the row's
//     state, and the statement runs once more. Between the two the row can
//     be routable under this upstream session. A replay that fails counts
//     as a failed statement.
//   - The play never reached Postgres, so there is no row to ask or to write.
//     The copy is hidden here; a hidden copy is never persisted as routable.
//   - The statement failed. The copy is hidden here without a row write and
//     keeps the writes it owes the row, and the error has the caller retry.
//     The retry runs the statement again. If that matches nothing and the
//     hidden copy still owes writes, retireHiddenCopy replays them and
//     retires the row in one transaction, when the row then names this
//     upstream session. The copy stays hidden even if the row turns out to
//     have moved.
func (d *DurableCompatPlaybackStore) RetireUpstreamSession(upstreamSessionID string) (bool, error) {
	// An empty id would match every play that has not started yet.
	if upstreamSessionID == "" {
		return false, nil
	}
	if d.pool == nil {
		return d.mem.RetireUpstreamSession(upstreamSessionID)
	}
	rows, err := d.retireUpstreamRows(upstreamSessionID)
	if err == nil && len(rows) == 0 {
		if retired, hiddenErr := d.retireHiddenCopy(upstreamSessionID); retired || hiddenErr != nil {
			return retired, hiddenErr
		}
		var replayed bool
		if replayed, err = d.replayOwedWrites(upstreamSessionID); replayed && err == nil {
			rows, err = d.retireUpstreamRows(upstreamSessionID)
		}
	}
	for _, row := range rows {
		// Hide a copy this process caches now; read any other from the row.
		d.invalidateValidation(row[0], row[1])
		_ = d.hideCachedCopy(row[0], row[1])
	}
	if len(rows) > 0 {
		return true, nil
	}
	play, ok := d.cachedRetirablePlay(upstreamSessionID)
	if !ok {
		return false, err
	}
	if err == nil && !d.isUnpersisted(play.ID) {
		// The row answered, and this copy is behind it: read it again
		// before routing the play from the copy.
		d.invalidateValidation(play.ID, play.CompatToken)
		return false, nil
	}
	// A failed statement keeps the writes the copy owes the row: the retry
	// needs them to find and retire the row (retireHiddenCopy).
	return d.hideCopyStillOnUpstream(play.ID, play.CompatToken, upstreamSessionID, err != nil), err
}

// replayOwedWrites sends the writes that this process's routable copy on an
// upstream session owes its row through Update, and reports whether there
// were any. A replay that fails is a failed retirement, not an answer from
// the row: the copy still routes the upstream session and the row has not
// heard of it, so the error goes back to the caller.
func (d *DurableCompatPlaybackStore) replayOwedWrites(upstreamSessionID string) (bool, error) {
	play, ok := d.cachedRetirablePlay(upstreamSessionID)
	if !ok || d.isUnpersisted(play.ID) || !d.hasPendingUpdates(play.ID) {
		return false, nil
	}
	err := d.Update(play.ID, func(*PlaybackSession) error { return nil })
	if errors.Is(err, ErrSessionNotFound) {
		// The copy went away meanwhile; the row answers on its own.
		err = nil
	}
	return true, err
}

// hideCopyStillOnUpstream hides this process's copy of a play, and writes no
// row, only while the copy still names the upstream session with a retired
// play method: a switch that landed after the caller looked the copy up
// leaves the play it attached alone.
func (d *DurableCompatPlaybackStore) hideCopyStillOnUpstream(id, compatToken, upstreamSessionID string, keepOwedWrites bool) bool {
	unlockSession := d.lockSessionMutation(id)
	defer unlockSession()
	d.cacheMutationMu.RLock()
	defer d.finishCacheMutation(id, compatToken)
	if !d.mem.retireIfOnUpstream(id, upstreamSessionID) {
		return false
	}
	if !keepOwedWrites {
		d.clearPendingUpdates(id)
	}
	return true
}

// retireHiddenCopy finishes a retirement that a failed statement left half
// done: this process hid its copy and kept the writes it owed the row, which
// may include the upstream session itself. One transaction replays those
// writes onto the row and retires it if it then names the upstream session
// with a retired play method, so this step does not leave the row routable
// under that session, and the copy stays hidden. A row that names anything
// else is left as it is, and the owed writes are dropped with the hidden
// copy.
//
// Until this runs, an Update by play id on the hidden copy would load the
// row over it and commit the owed writes, leaving the row routable under the
// ended session until the next retry retires it. Only a request that was
// already past its lookup when the copy was hidden makes such an Update.
func (d *DurableCompatPlaybackStore) retireHiddenCopy(upstreamSessionID string) (bool, error) {
	play, ok := d.mem.findOnUpstream(upstreamSessionID, true)
	if !ok || !adminEndRetiresPlay(play.UpstreamPlayMethod) || !d.hasPendingUpdates(play.ID) {
		return false, nil
	}
	unlockSession := d.lockSessionMutation(play.ID)
	defer unlockSession()
	committed, err := d.updateDB(play.ID, d.pendingUpdatesSnapshot(play.ID), func(row *PlaybackSession) error {
		if row.UpstreamSessionID != upstreamSessionID || !adminEndRetiresPlay(row.UpstreamPlayMethod) {
			return errUpstreamReplaced
		}
		row.Terminal = true
		return nil
	})
	var rejected *compatUpdateRejectedError
	if err != nil && !errors.As(err, &rejected) {
		// The owed writes stay for the next retry.
		return false, err
	}
	d.clearPendingUpdates(play.ID)
	d.invalidateValidation(play.ID, play.CompatToken)
	return committed != nil, nil
}

// cachedRetirablePlay returns this process's routable copy of the play on an
// upstream session, when an administrator's end retires its play method.
func (d *DurableCompatPlaybackStore) cachedRetirablePlay(upstreamSessionID string) (*PlaybackSession, bool) {
	play, ok := d.mem.FindByUpstreamSessionID(upstreamSessionID)
	if !ok || !adminEndRetiresPlay(play.UpstreamPlayMethod) {
		return nil, false
	}
	return play, true
}

// hideCachedCopy is the cache half of HideFromRouting: it hides this
// process's copy of a play and writes no row. A write by play id could
// retire a play that another server has since moved.
func (d *DurableCompatPlaybackStore) hideCachedCopy(id, compatToken string) error {
	unlockSession := d.lockSessionMutation(id)
	defer unlockSession()
	d.cacheMutationMu.RLock()
	defer d.finishCacheMutation(id, compatToken)
	if err := d.mem.HideFromRouting(id, compatToken); err != nil {
		return err
	}
	d.clearPendingUpdates(id)
	return nil
}

// retireUpstreamRows marks the rows of a server-produced play on an upstream
// session terminal and returns their id and compat token. It does not take
// the caller's context: the retirement must finish after the administrator's
// request is canceled, and the stop fallback has no request.
func (d *DurableCompatPlaybackStore) retireUpstreamRows(upstreamSessionID string) ([][2]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	rows, err := d.pool.Query(ctx, `
		UPDATE jellycompat_playback_sessions
		SET data = jsonb_set(data, '{Terminal}', 'true'::jsonb, true)
		WHERE data->>'UpstreamSessionID' = $1 AND expires_at > $2
			AND COALESCE((data->>'Terminal')::boolean, false) = false
			AND data->>'UpstreamPlayMethod' = ANY($3)
		RETURNING id, compat_token
	`, upstreamSessionID, d.now(), adminEndRetiredMethods)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var retired [][2]string
	for rows.Next() {
		var id, compatToken string
		if err := rows.Scan(&id, &compatToken); err != nil {
			return nil, err
		}
		retired = append(retired, [2]string{id, compatToken})
	}
	// A result that fails partway does not say whether the statement
	// committed. Report it as a failed statement, with no rows, so the
	// caller hides its own copy and retries.
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return retired, nil
}

// StageTerminal hides a session and persists the provider event under a row
// lock. This merge keeps an authoritative Stopped event from being overwritten
// by a later ActiveEncodings fallback on another server process.
func (d *DurableCompatPlaybackStore) StageTerminal(
	id string,
	compatToken string,
	event watchsync.ScrobbleEvent,
	authoritative bool,
) (*PlaybackSession, error) {
	if d.pool == nil {
		return d.mem.StageTerminal(id, compatToken, event, authoritative)
	}
	unlockSession := d.lockSessionMutation(id)
	defer unlockSession()
	d.cacheMutationMu.RLock()
	defer d.finishCacheMutation(id, compatToken)
	if err := d.hideOwnedPlayLocked(id, compatToken); err != nil {
		return nil, err
	}
	d.clearPendingUpdates(id)
	if d.isUnpersisted(id) {
		cached, ok := d.mem.GetFinalizable(id, compatToken)
		if !ok {
			return nil, ErrSessionNotFound
		}
		candidate := *cached
		eventCopy := event
		candidate.Terminal = true
		candidate.TerminalAuthoritative = authoritative
		candidate.TerminalScrobbleEvent = &eventCopy
		candidate.TerminalEventVersion++
		if _, err := d.insertIfAbsent(&candidate); err != nil {
			return nil, err
		}
		d.clearUnpersisted(id)
	}

	committed, err := d.stageTerminalDB(id, compatToken, event, authoritative)
	if err != nil {
		slog.Warn("stage durable compat terminal event failed", "error", err, "play_session_id", playSessionFingerprint(id))
		return nil, err
	}
	if committed == nil {
		d.mem.Delete(id)
		return nil, ErrSessionNotFound
	}
	d.mem.Delete(id)
	d.mem.Put(*committed)
	d.markIDValidated(committed.ID)
	return committed, nil
}

func (d *DurableCompatPlaybackStore) stageTerminalDB(
	id string,
	compatToken string,
	event watchsync.ScrobbleEvent,
	authoritative bool,
) (*PlaybackSession, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var raw []byte
	err = tx.QueryRow(ctx, `
		SELECT data
		FROM jellycompat_playback_sessions
		WHERE id = $1 AND compat_token = $2 AND expires_at > $3
		FOR UPDATE
	`, id, compatToken, d.now()).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	var session PlaybackSession
	if err := json.Unmarshal(raw, &session); err != nil {
		return nil, err
	}
	if !session.TerminalAuthoritative || authoritative {
		eventCopy := event
		session.TerminalScrobbleEvent = &eventCopy
		session.TerminalAuthoritative = authoritative
		session.TerminalEventVersion++
	}
	session.Terminal = true
	session.UpdatedAt = d.now()
	data, err := marshalPlaybackSession(session)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE jellycompat_playback_sessions SET data = $2 WHERE id = $1`, id, data); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &session, nil
}

// A terminal marker without an event must not evict the only queued stop
// during cache revalidation. The start itself may still be queued, so
// compare start times only after replay on the locked row.
func (d *DurableCompatPlaybackStore) hasPendingStopForMarker(row *PlaybackSession) bool {
	if row.TerminalScrobbleEvent != nil || row.TranscodeStarted || row.Recipe != nil || !d.hasPendingUpdates(row.ID) {
		return false
	}
	local, ok := d.mem.GetFinalizable(row.ID, row.CompatToken)
	return ok && local.Terminal && local.TerminalScrobbleEvent != nil && local.UpstreamSessionID == row.UpstreamSessionID
}

// A failed Update can leave the stop and its terminal marker in this cache
// alone. Before leasing the stop, replay the guarded updates on the locked
// row. A replacement on another replica must not inherit the refusal.
func (d *DurableCompatPlaybackStore) flushPendingStop(id, compatToken string) error {
	pending := d.pendingUpdatesSnapshot(id)
	if len(pending) == 0 {
		return nil
	}
	cached, ok := d.mem.GetFinalizable(id, compatToken)
	if !ok || !cached.Terminal || cached.TerminalScrobbleEvent == nil {
		return nil
	}
	if d.isUnpersisted(id) {
		if _, err := d.insertIfAbsent(cached); err != nil {
			return err
		}
		d.clearUnpersisted(id)
	}
	_, err := d.updateDB(id, pending, func(row *PlaybackSession) error {
		if row.CompatToken != compatToken || row.UpstreamSessionID != cached.UpstreamSessionID ||
			!row.ResumeScrobbleSentAt.Equal(cached.ResumeScrobbleSentAt) || !row.Terminal || row.TerminalScrobbleEvent == nil {
			return ErrSessionNotFound
		}
		return nil
	})
	var rejected *compatUpdateRejectedError
	if errors.As(err, &rejected) {
		d.mem.Put(*rejected.current)
		err = rejected.err
	} else if err != nil {
		return err
	}
	d.consumePendingUpdates(id, pending[len(pending)-1].sequence)
	return err
}

// ClaimTerminal leases one pending terminal event across processes without
// deleting its retry state. Expired leases can be reclaimed after a crash.
func (d *DurableCompatPlaybackStore) ClaimTerminal(id, compatToken string, claimUntil time.Time) (*PlaybackSession, error) {
	if d.pool == nil {
		return d.mem.ClaimTerminal(id, compatToken, claimUntil)
	}
	unlockSession := d.lockSessionMutation(id)
	defer unlockSession()
	d.cacheMutationMu.RLock()
	defer d.finishCacheMutation(id, compatToken)

	if err := d.flushPendingStop(id, compatToken); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	leaseDuration := claimUntil.Sub(d.now())
	if leaseDuration <= 0 {
		leaseDuration = compatTerminalClaimLease
	}
	var dbNow time.Time
	if err := d.pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&dbNow); err != nil {
		return nil, err
	}
	durableClaimUntil := dbNow.Add(leaseDuration).UTC().Truncate(time.Microsecond)
	claimText := durableClaimUntil.Format(time.RFC3339Nano)
	var raw []byte
	err := d.pool.QueryRow(ctx, `
		UPDATE jellycompat_playback_sessions
		SET data = jsonb_set(
			jsonb_set(data, '{TerminalClaimUntil}', to_jsonb($4::text), true),
			'{TerminalClaimVersion}',
			to_jsonb(COALESCE((data->>'TerminalEventVersion')::bigint, 0)),
			true
		)
		WHERE id = $1
			AND compat_token = $2
			AND expires_at > $5
			AND COALESCE((data->>'Terminal')::boolean, false) = true
			AND COALESCE(data->'TerminalScrobbleEvent' <> 'null'::jsonb, false)
			AND COALESCE(
				NULLIF(data->>'TerminalClaimUntil', '0001-01-01T00:00:00Z')::timestamptz,
				'-infinity'::timestamptz
			) <= $3
			AND (
				COALESCE((data->>'TerminalFallbackSent')::boolean, false) = false
				OR COALESCE((data->>'TerminalAuthoritative')::boolean, false) = true
			)
		RETURNING data
	`, id, compatToken, dbNow, claimText, d.now()).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		var exists bool
		existsErr := d.pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM jellycompat_playback_sessions
				WHERE id = $1 AND compat_token = $2 AND expires_at > $3
			)
		`, id, compatToken, d.now()).Scan(&exists)
		if existsErr != nil {
			return nil, existsErr
		}
		if exists {
			return nil, ErrTerminalClaimUnavailable
		}
		return nil, ErrSessionNotFound
	}
	if err != nil {
		slog.Warn("claim compat terminal event failed", "error", err, "play_session_id", playSessionFingerprint(id))
		return nil, err
	}

	var session PlaybackSession
	if err := json.Unmarshal(raw, &session); err != nil {
		slog.Warn("unmarshal claimed compat terminal event failed", "error", err, "play_session_id", playSessionFingerprint(id))
		return nil, err
	}
	d.mem.Delete(id)
	d.mem.Put(session)
	d.markIDValidated(session.ID)
	return &session, nil
}

// ReleaseTerminalClaim releases an exact lease and optionally records that the
// provisional ActiveEncodings fallback reached the durable watch-sync queue.
func (d *DurableCompatPlaybackStore) ReleaseTerminalClaim(
	id string,
	compatToken string,
	claimUntil time.Time,
	claimVersion int64,
	fallbackSent bool,
) {
	if d.pool == nil {
		d.mem.ReleaseTerminalClaim(id, compatToken, claimUntil, claimVersion, fallbackSent)
		return
	}
	unlockSession := d.lockSessionMutation(id)
	defer unlockSession()
	d.cacheMutationMu.RLock()
	defer d.finishCacheMutation(id, compatToken)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var raw []byte
	err := d.pool.QueryRow(ctx, `
		UPDATE jellycompat_playback_sessions
		SET data = CASE WHEN $5
			THEN jsonb_set(data - 'TerminalClaimUntil' - 'TerminalClaimVersion', '{TerminalFallbackSent}', 'true'::jsonb, true)
			ELSE data - 'TerminalClaimUntil' - 'TerminalClaimVersion'
		END
		WHERE id = $1
			AND compat_token = $2
			AND (data->>'TerminalClaimUntil')::timestamptz = $3
			AND COALESCE((data->>'TerminalClaimVersion')::bigint, 0) = $4
		RETURNING data
	`, id, compatToken, claimUntil, claimVersion, fallbackSent).Scan(&raw)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			slog.Warn("release compat terminal event claim failed", "error", err, "play_session_id", playSessionFingerprint(id))
		}
		d.mem.ReleaseTerminalClaim(id, compatToken, claimUntil, claimVersion, fallbackSent)
		return
	}
	var session PlaybackSession
	if err := json.Unmarshal(raw, &session); err == nil {
		d.mem.Delete(id)
		d.mem.Put(session)
		d.markIDValidated(session.ID)
	}
}

// CompleteTerminal deletes an authoritatively queued event only while the
// caller still owns its exact lease.
func (d *DurableCompatPlaybackStore) CompleteTerminal(
	id string,
	compatToken string,
	claimUntil time.Time,
	claimVersion int64,
) {
	if d.pool == nil {
		d.mem.CompleteTerminal(id, compatToken, claimUntil, claimVersion)
		return
	}
	unlockSession := d.lockSessionMutation(id)
	defer unlockSession()
	d.cacheMutationMu.RLock()
	defer d.finishCacheMutation(id, compatToken)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	tag, err := d.pool.Exec(ctx, `
		DELETE FROM jellycompat_playback_sessions
		WHERE id = $1
			AND compat_token = $2
			AND COALESCE((data->>'TerminalAuthoritative')::boolean, false) = true
			AND (data->>'TerminalClaimUntil')::timestamptz = $3
			AND COALESCE((data->>'TerminalClaimVersion')::bigint, 0) = $4
			AND COALESCE((data->>'TerminalEventVersion')::bigint, 0) = $4
	`, id, compatToken, claimUntil, claimVersion)
	if err != nil {
		slog.Warn("complete compat terminal event failed", "error", err, "play_session_id", playSessionFingerprint(id))
		return
	}
	if tag.RowsAffected() > 0 {
		d.mem.Delete(id)
		d.invalidateValidation(id, compatToken)
	}
}

// GetFinalizable reads an active or terminal caller-owned session, checking the
// process cache before the durable row.
func (d *DurableCompatPlaybackStore) GetFinalizable(id, compatToken string) (*PlaybackSession, bool) {
	return d.getFinalizable(id, compatToken, true)
}

func (d *DurableCompatPlaybackStore) getFinalizable(id, compatToken string, retryEviction bool) (*PlaybackSession, bool) {
	if d.pool == nil {
		return d.mem.GetFinalizable(id, compatToken)
	}
	cached, cachedOK := d.mem.GetFinalizable(id, compatToken)
	if cachedOK && !d.shouldRevalidateID(id) {
		return cached, cachedOK
	}
	if !cachedOK {
		_ = d.shouldRevalidateID(id)
	}
	generation := d.idGenerationSnapshot(id)
	session, ok, err := d.load(id)
	if err != nil {
		return cached, cachedOK
	}
	d.cacheMutationMu.Lock()
	if current := d.idGenerationSnapshot(id); generation != current {
		d.invalidateValidation(id, "")
		if retryEviction && current.evicted {
			d.cacheMutationMu.Unlock()
			return d.getFinalizable(id, compatToken, false)
		}
		defer d.cacheMutationMu.Unlock()
		return d.mem.GetFinalizable(id, compatToken)
	}
	defer d.cacheMutationMu.Unlock()
	if ok && session.Terminal && !d.hasPendingStopForMarker(session) {
		d.clearPendingUpdates(id)
	} else if ok && d.hasPendingUpdates(id) {
		if current, currentOK := d.mem.GetFinalizable(id, compatToken); currentOK {
			return current, true
		}
	}
	if ok && !session.Terminal {
		if local, localOK := d.mem.GetFinalizable(id, compatToken); localOK && local.Terminal {
			return local, true
		}
	}
	if !ok {
		if current, currentOK := d.mem.GetFinalizable(id, compatToken); currentOK && d.repairUnpersisted(current) {
			return d.mem.GetFinalizable(id, compatToken)
		}
		d.clearUnpersisted(id)
		d.clearPendingUpdates(id)
		d.mem.Delete(id)
		if cachedOK {
			d.bumpCacheGenerations(id, "")
		}
		return nil, false
	}
	d.clearUnpersisted(id)
	d.mem.Put(*session)
	d.bumpCacheGenerations(id, session.CompatToken)
	return d.mem.GetFinalizable(id, compatToken)
}

// Update modifies the session in place under the cache's lock (in-process
// atomicity), then persists the result. The session is loaded from Postgres into
// the cache first when absent so an update after a restart still applies.
//
// The DB persist is atomic against concurrent writers: it re-reads the
// authoritative row under SELECT ... FOR UPDATE inside a transaction, re-applies
// fn to that row, and upserts the result before committing. This stops two
// processes (or a cache-evicted writer racing another) from clobbering each
// other's JSON with a blind whole-document upsert — e.g. a transcode-recipe
// write being lost to a concurrent upstream-session write. When fn rejects that
// row, Update returns fn's error and refreshes the cache from the row, so a
// compare-and-swap that won against a stale cache still loses to another
// replica's commit. The DB step is still best-effort for availability: a DB
// failure is logged and the in-memory mutation stands, but a successful DB
// read-modify-write is never silently lost.
func (d *DurableCompatPlaybackStore) Update(id string, fn func(*PlaybackSession) error) error {
	if d.pool == nil {
		return d.mem.Update(id, fn)
	}
	unlockSession := d.lockSessionMutation(id)
	defer unlockSession()
	d.cacheMutationMu.RLock()
	defer func() {
		d.finishCacheMutation(id, d.mem.compatTokenForID(id))
	}()
	if _, ok := d.mem.Get(id); !ok {
		if s, ok, err := d.load(id); err == nil && ok {
			d.mem.Put(*s)
			d.markIDValidated(s.ID)
		}
	}
	if err := d.mem.Update(id, fn); err != nil {
		return err
	}
	pending := d.pendingUpdatesSnapshot(id)
	committed, err := d.updateDB(id, pending, fn)
	var rejected *compatUpdateRejectedError
	if errors.As(err, &rejected) {
		// Another writer (usually another replica) changed the row so fn no
		// longer applies, though it passed against this cache. The row wins:
		// replace the cache copy fn already mutated and return fn's error, as the
		// in-memory store would, so compare-and-swap callers learn they lost.
		d.mem.Put(*rejected.current)
		d.markIDValidated(id)
		return rejected.err
	}
	if committed != nil {
		// Refresh the cache from the DB-authoritative committed row so the cache
		// reflects any concurrent writer's fields that fn merged on top of.
		// A successful update resolves an uncertain initial Put.
		d.clearUnpersisted(committed.ID)
		d.mem.Put(*committed)
		d.markIDValidated(committed.ID)
		if len(pending) > 0 {
			d.consumePendingUpdates(id, pending[len(pending)-1].sequence)
		}
	}
	if err != nil {
		token := d.mem.compatTokenForID(id)
		d.appendPendingUpdate(id, token, fn)
		// A single failed write need not leave the stop in memory until
		// delivery. Retry once before the caller frees the native slot.
		if cached, ok := d.mem.GetFinalizable(id, token); ok && cached.Terminal && cached.TerminalScrobbleEvent != nil {
			if retryErr := d.flushPendingStop(id, token); retryErr == nil || errors.Is(retryErr, ErrSessionNotFound) {
				return retryErr
			}
		}
		// The in-memory mutation stands (live state is correct), but the durable
		// row was NOT updated: surface the failure so durability-sensitive callers
		// (recipe/upstream-session writes that promise restart resilience) can roll
		// back or fail rather than reporting a session as restart-safe when a later
		// restart would reload a stale row or 404. A genuinely absent/expired row
		// and a nil pool are not durability failures and return nil (best-effort,
		// unchanged) — only real DB round-trip errors propagate.
		return fmt.Errorf("durably persist compat playback session %s: %w", playSessionFingerprint(id), err)
	}
	return nil
}

// updateDB replays pending, then applies fn, to the DB-authoritative row inside
// a transaction using SELECT ... FOR UPDATE, then upserts and commits. It
// returns the committed session when the round-trip succeeded. A nil pool or a
// genuinely missing/expired row returns (nil, nil): there is no durable row to
// update, so this is treated as best-effort (the caller keeps the in-memory
// mutation), not a durability failure. When fn rejects the row it returns a
// *compatUpdateRejectedError and writes nothing. A real DB round-trip error
// returns (nil, err) so the caller can learn the session was not durably
// persisted. fn is expected to be idempotent — it is applied to the cache copy
// and again to the DB-authoritative copy.
func (d *DurableCompatPlaybackStore) updateDB(
	id string,
	pending []pendingCompatPlaybackUpdate,
	fn func(*PlaybackSession) error,
) (*PlaybackSession, error) {
	if d.pool == nil {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	tx, err := d.pool.Begin(ctx)
	if err != nil {
		slog.Warn("begin compat playback session update tx failed", "error", err, "play_session_id", playSessionFingerprint(id))
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var raw []byte
	err = tx.QueryRow(ctx,
		`SELECT data FROM jellycompat_playback_sessions WHERE id = $1 AND expires_at > $2 FOR UPDATE`,
		id, d.now(),
	).Scan(&raw)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// No durable row to update (never persisted or already expired): not a
			// durability failure — best-effort, the in-memory mutation stands.
			return nil, nil
		}
		slog.Warn("load compat playback session for update failed", "error", err, "play_session_id", playSessionFingerprint(id))
		return nil, err
	}

	var session PlaybackSession
	if err := json.Unmarshal(raw, &session); err != nil {
		slog.Warn("unmarshal compat playback session for update failed", "error", err, "play_session_id", playSessionFingerprint(id))
		return nil, err
	}
	for _, update := range pending {
		candidate := session
		if err := update.apply(&candidate); err != nil {
			// A write queued after an earlier DB failure no longer applies to the
			// row, e.g. its compare-and-swap lost to another replica meanwhile.
			// Drop it; committing consumes it with the rest of the queue.
			slog.Warn("drop pending compat playback session update", "error", err, "play_session_id", playSessionFingerprint(id))
			continue
		}
		session = candidate
	}
	// Like the in-memory store, fn mutates a copy so a rejection leaves session
	// as the row the caller must adopt.
	candidate := session
	if err := fn(&candidate); err != nil {
		return nil, &compatUpdateRejectedError{current: &session, err: err}
	}
	session = candidate
	session.UpdatedAt = d.now()

	data, err := marshalPlaybackSession(session)
	if err != nil {
		slog.Warn("marshal compat playback session for update failed", "error", err, "play_session_id", playSessionFingerprint(id))
		return nil, err
	}
	expiresAt := session.ExpiresAt
	if expiresAt.IsZero() {
		expiresAt = d.now().Add(d.ttl)
	}
	if _, err := tx.Exec(ctx, upsertSessionQuery, session.ID, session.CompatToken, session.UserID, data, expiresAt); err != nil {
		slog.Warn("persist compat playback session update failed", "error", err, "play_session_id", playSessionFingerprint(id))
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		slog.Warn("commit compat playback session update failed", "error", err, "play_session_id", playSessionFingerprint(id))
		return nil, err
	}
	return &session, nil
}

// FindByRoute periodically refreshes the caller's bounded durable row set before
// resolving a route. A refresh failure leaves the cached routing set intact.
func (d *DurableCompatPlaybackStore) FindByRoute(compatToken, routeID string) (*PlaybackSession, *PlaybackMediaSource, bool) {
	// An empty compat token cannot be pushed into a bounded, indexed DB query, so
	// the only DB fallback would be loading every live row and scanning it on this
	// request goroutine — an O(table) cliff. The sole caller
	// (resolvePlaybackRoute) always passes a non-empty compat token, so the
	// empty-token DB fallback is never load-bearing for route resolution; return
	// the in-memory result rather than incurring a full-table scan.
	if compatToken == "" {
		return d.mem.FindByRoute(compatToken, routeID)
	}
	cachedSession, cachedSource, cachedOK := d.mem.FindByRoute(compatToken, routeID)
	if cachedOK && !d.shouldRevalidateToken(compatToken) {
		return cachedSession, cachedSource, true
	}
	_ = d.loadByCompatToken(compatToken)
	return d.mem.FindByRoute(compatToken, routeID)
}

// LookupByRoute is FindByRoute that reports a failed refresh: when the
// caller's rows could not be loaded and no cached session serves the route, it
// returns the error instead of not-found, so a brief outage is not answered as
// a missing session.
func (d *DurableCompatPlaybackStore) LookupByRoute(compatToken, routeID string) (*PlaybackSession, *PlaybackMediaSource, bool, error) {
	if compatToken == "" {
		session, source, ok := d.mem.FindByRoute(compatToken, routeID)
		return session, source, ok, nil
	}
	cachedSession, cachedSource, cachedOK := d.mem.FindByRoute(compatToken, routeID)
	if cachedOK && !d.shouldRevalidateToken(compatToken) {
		return cachedSession, cachedSource, true, nil
	}
	err := d.loadByCompatToken(compatToken)
	// A concurrent refresh can populate a cold route while invalidating
	// our snapshot. Use the winning cache entry without another DB read.
	session, source, ok := d.mem.FindByRoute(compatToken, routeID)
	if err != nil && !cachedOK && !ok {
		return nil, nil, false, err
	}
	return session, source, ok, nil
}

// FindFinalizableByRoute is the terminal-aware, uniqueness-enforcing route
// lookup used only by authenticated Stopped reports.
func (d *DurableCompatPlaybackStore) FindFinalizableByRoute(
	compatToken, routeID string,
) (*PlaybackSession, *PlaybackMediaSource, bool) {
	if compatToken == "" {
		return d.mem.FindFinalizableByRoute(compatToken, routeID)
	}
	cachedSession, cachedSource, cachedOK := d.mem.FindFinalizableByRoute(compatToken, routeID)
	if cachedOK && !d.shouldRevalidateToken(compatToken) {
		return cachedSession, cachedSource, true
	}
	_ = d.loadByCompatToken(compatToken)
	return d.mem.FindFinalizableByRoute(compatToken, routeID)
}

// FindByClientPlaySessionID resolves the client-generated PlaySessionId alias,
// checking the cache first and falling back to loading the compat token's live
// rows from Postgres into the cache (same bounded fallback as FindByRoute; the
// alias uniqueness check runs against the repopulated cache).
func (d *DurableCompatPlaybackStore) FindByClientPlaySessionID(compatToken, clientPlaySessionID string) (*PlaybackSession, bool) {
	if compatToken == "" {
		return d.mem.FindByClientPlaySessionID(compatToken, clientPlaySessionID)
	}
	cached, cachedOK := d.mem.FindByClientPlaySessionID(compatToken, clientPlaySessionID)
	if cachedOK && !d.shouldRevalidateToken(compatToken) {
		return cached, true
	}
	_ = d.loadByCompatToken(compatToken)
	return d.mem.FindByClientPlaySessionID(compatToken, clientPlaySessionID)
}

// FindFinalizableByClientPlaySessionID is the terminal-aware alias lookup used
// only by authenticated Stopped reports.
func (d *DurableCompatPlaybackStore) FindFinalizableByClientPlaySessionID(
	compatToken, clientPlaySessionID, routeItemID, mediaSourceID string,
) (*PlaybackSession, bool) {
	if compatToken == "" {
		return d.mem.FindFinalizableByClientPlaySessionID(
			compatToken, clientPlaySessionID, routeItemID, mediaSourceID,
		)
	}
	cached, cachedOK := d.mem.FindFinalizableByClientPlaySessionID(
		compatToken, clientPlaySessionID, routeItemID, mediaSourceID,
	)
	if cachedOK && !d.shouldRevalidateToken(compatToken) {
		return cached, true
	}
	_ = d.loadByCompatToken(compatToken)
	return d.mem.FindFinalizableByClientPlaySessionID(
		compatToken, clientPlaySessionID, routeItemID, mediaSourceID,
	)
}

// FindStreamGrants finds candidate rows by client address across replicas,
// then validates each through Get so cached and pending state stay
// authoritative.
func (d *DurableCompatPlaybackStore) FindStreamGrants(routeItemID, mediaSourceID, clientIP, clientPeer string, maxIdle time.Duration) []*PlaybackSession {
	if d.pool == nil {
		return d.mem.FindStreamGrants(routeItemID, mediaSourceID, clientIP, clientPeer, maxIdle)
	}
	if routeItemID == "" || mediaSourceID == "" || clientIP == "" || clientPeer == "" {
		return nil
	}
	activeSince := d.now().Add(-maxIdle)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	rows, err := d.pool.Query(ctx, `
		SELECT id
		FROM jellycompat_playback_sessions
		WHERE expires_at > $1
			AND data->>'ClientIP' = $2
			AND COALESCE((data->>'Terminal')::boolean, false) = false
			AND (data->>'UpdatedAt')::timestamptz >= $3
		ORDER BY (data->>'UpdatedAt')::timestamptz DESC
		LIMIT 32
	`, d.now(), clientIP, activeSince)
	if err != nil {
		return d.mem.FindStreamGrants(routeItemID, mediaSourceID, clientIP, clientPeer, maxIdle)
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	if rows.Err() != nil {
		return d.mem.FindStreamGrants(routeItemID, mediaSourceID, clientIP, clientPeer, maxIdle)
	}
	now := d.now()
	var matches []*PlaybackSession
	for _, id := range ids {
		if session, ok := d.Get(id); ok && streamGrantMatches(session, routeItemID, mediaSourceID, clientIP, clientPeer, activeSince, now) {
			matches = append(matches, session)
		}
	}
	return newestStreamGrantsFirst(matches)
}

// FindByUpstreamSessionID serves process-local lifecycle callbacks. A local
// ffmpeg crash can only belong to a session already present in this process's
// cache, so no unindexed JSON scan of the durable table is needed.
func (d *DurableCompatPlaybackStore) FindByUpstreamSessionID(upstreamSessionID string) (*PlaybackSession, bool) {
	candidate, ok := d.mem.FindByUpstreamSessionID(upstreamSessionID)
	if !ok || d.pool == nil {
		return candidate, ok
	}
	validated, ok := d.Get(candidate.ID)
	if !ok || validated.UpstreamSessionID != upstreamSessionID {
		return nil, false
	}
	return validated, true
}

// pendingTerminalSQL matches a session row whose terminal provider event has
// yet to be delivered.
const pendingTerminalSQL = `COALESCE((data->>'Terminal')::boolean, false) = true
				AND COALESCE(data->'TerminalScrobbleEvent' <> 'null'::jsonb, false)
				AND (
					COALESCE((data->>'TerminalFallbackSent')::boolean, false) = false
					OR COALESCE((data->>'TerminalAuthoritative')::boolean, false) = true
				)`

// ListPendingTerminals loads durable terminal events that need first delivery
// or an authoritative retry. Successfully delivered provisional fallbacks stay
// stored for late Stopped replacement but are excluded from recovery scans.
func (d *DurableCompatPlaybackStore) ListPendingTerminals(ctx context.Context, limit int) ([]PlaybackSession, error) {
	if d.pool == nil {
		return d.mem.ListPendingTerminals(ctx, limit)
	}
	if limit <= 0 {
		limit = 100
	}
	d.pendingCursorMu.Lock()
	defer d.pendingCursorMu.Unlock()

	query := func(afterID string) ([]PlaybackSession, error) {
		rows, err := d.pool.Query(ctx, `
			SELECT data
			FROM jellycompat_playback_sessions
			WHERE expires_at > $1
				AND ($2 = '' OR id > $2)
				AND `+pendingTerminalSQL+`
			ORDER BY id ASC
			LIMIT $3
		`, d.now(), afterID, limit)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		result := make([]PlaybackSession, 0, limit)
		for rows.Next() {
			var raw []byte
			if err := rows.Scan(&raw); err != nil {
				return nil, err
			}
			var session PlaybackSession
			if err := json.Unmarshal(raw, &session); err != nil {
				return nil, err
			}
			result = append(result, session)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return result, nil
	}

	result, err := query(d.pendingCursor)
	if err != nil {
		return nil, err
	}
	if len(result) == 0 && d.pendingCursor != "" {
		d.pendingCursor = ""
		result, err = query("")
		if err != nil {
			return nil, err
		}
	}
	if len(result) > 0 {
		d.pendingCursor = result[len(result)-1].ID
	} else {
		d.pendingCursor = ""
	}
	return result, nil
}

// DeleteExpired physically removes lapsed rows. Reads already filter on
// expires_at, so this only bounds table growth; run it on the janitor cadence.
func (d *DurableCompatPlaybackStore) DeleteExpired(ctx context.Context) (int64, error) {
	d.cacheMutationMu.Lock()
	expired := d.mem.deleteExpired()
	for id, compatToken := range expired {
		d.clearUnpersisted(id)
		d.clearPendingUpdates(id)
		d.invalidateValidation(id, compatToken)
		d.bumpCacheGenerations(id, compatToken)
	}
	d.cacheMutationMu.Unlock()
	if d.pool == nil {
		return 0, nil
	}
	tag, err := d.pool.Exec(ctx, `DELETE FROM jellycompat_playback_sessions WHERE expires_at < $1`, d.now())
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

const upsertSessionQuery = `
	INSERT INTO jellycompat_playback_sessions (id, compat_token, user_id, data, expires_at)
	VALUES ($1, $2, $3, $4, $5)
	ON CONFLICT (id) DO UPDATE SET
		compat_token = EXCLUDED.compat_token,
		user_id      = EXCLUDED.user_id,
		data         = EXCLUDED.data,
		expires_at   = EXCLUDED.expires_at`

// upsert persists a session on the given context. The caller records failures
// while retaining the cache as the authoritative in-process state.
func (d *DurableCompatPlaybackStore) upsert(ctx context.Context, session PlaybackSession) error {
	if d.pool == nil {
		return nil
	}
	data, err := marshalPlaybackSession(session)
	if err != nil {
		slog.WarnContext(ctx, "marshal compat playback session failed", "component", "jellycompat", "error", err, "play_session_id", playSessionFingerprint(session.ID))
		return err
	}
	expiresAt := session.ExpiresAt
	if expiresAt.IsZero() {
		expiresAt = d.now().Add(d.ttl)
	}
	if _, err := d.pool.Exec(ctx, upsertSessionQuery, session.ID, session.CompatToken, session.UserID, data, expiresAt); err != nil {
		slog.WarnContext(ctx, "persist compat playback session failed", "component", "jellycompat", "error", err, "play_session_id", playSessionFingerprint(session.ID))
		return err
	}
	return nil
}

// insertIfAbsent repairs a session whose initial upsert failed without reviving
// a row that another process created or terminalized in the meantime.
func (d *DurableCompatPlaybackStore) insertIfAbsent(session *PlaybackSession) (bool, error) {
	data, err := marshalPlaybackSession(*session)
	if err != nil {
		return false, err
	}
	expiresAt := session.ExpiresAt
	if expiresAt.IsZero() {
		expiresAt = d.now().Add(d.ttl)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	tag, err := d.pool.Exec(ctx, `
		INSERT INTO jellycompat_playback_sessions (id, compat_token, user_id, data, expires_at)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (id) DO NOTHING
	`, session.ID, session.CompatToken, session.UserID, data, expiresAt)
	if err != nil {
		slog.Warn("repair unpersisted compat playback session failed", "error", err, "play_session_id", playSessionFingerprint(session.ID))
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// repairUnpersisted retries the creation write retained after Put failed. The
// insert never overwrites a row another process created or terminalized. The
// caller must hold cacheMutationMu.
func (d *DurableCompatPlaybackStore) repairUnpersisted(session *PlaybackSession) bool {
	if session == nil || !d.isUnpersisted(session.ID) {
		return false
	}
	if session.Terminal {
		// Terminal staging owns persistence because it also carries the provider
		// event needed for crash recovery. Never repair a terminal shell without
		// that event from an ordinary routing revalidation.
		return true
	}
	inserted, err := d.insertIfAbsent(session)
	if err != nil {
		return true
	}
	d.clearUnpersisted(session.ID)
	d.bumpCacheGenerations(session.ID, session.CompatToken)
	if inserted {
		return true
	}
	// A concurrent process created the row after the first load. Read its
	// authoritative state instead of overwriting it.
	durable, ok, err := d.load(session.ID)
	if err != nil {
		return true
	}
	if !ok {
		return false
	}
	d.mem.Put(*durable)
	return true
}

func (d *DurableCompatPlaybackStore) load(id string) (*PlaybackSession, bool, error) {
	if d.pool == nil {
		return nil, false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var raw []byte
	err := d.pool.QueryRow(ctx,
		`SELECT data FROM jellycompat_playback_sessions WHERE id = $1 AND expires_at > $2`, id, d.now(),
	).Scan(&raw)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, false, nil
		}
		slog.Warn("load compat playback session failed", "error", err, "play_session_id", playSessionFingerprint(id))
		return nil, false, err
	}
	var session PlaybackSession
	if err := json.Unmarshal(raw, &session); err != nil {
		slog.Warn("unmarshal compat playback session failed", "error", err, "play_session_id", playSessionFingerprint(id))
		return nil, false, err
	}
	return &session, true, nil
}

// loadByCompatToken loads the live rows for a (non-empty) compat token into the
// cache so a subsequent cache scan can resolve the route. The query is bounded by
// the indexed compat_token predicate; FindByRoute never calls it with an empty
// token (that would be an unbounded full-table load).
func (d *DurableCompatPlaybackStore) loadByCompatToken(compatToken string) error {
	if d.pool == nil || compatToken == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	generation := d.tokenGenerationSnapshot(compatToken)
	err := d.refreshCompatToken(ctx, compatToken, generation)
	if !errors.Is(err, errCompatIdentityChanged) {
		return err
	}
	// Retry only a single expiry eviction. Any other change could include
	// a local delete that did not reach Postgres. Pin the retry to this
	// generation so a later stop invalidates the second snapshot too.
	current := d.tokenGenerationSnapshot(compatToken)
	if !current.evicted || current.epoch != generation.epoch || current.value != generation.value+1 {
		return err
	}
	return d.refreshCompatToken(ctx, compatToken, current)
}

func (d *DurableCompatPlaybackStore) refreshCompatToken(ctx context.Context, compatToken string, generation compatCacheGeneration) error {
	rows, err := d.pool.Query(ctx,
		`SELECT data FROM jellycompat_playback_sessions WHERE compat_token = $1 AND expires_at > $2`,
		compatToken, d.now())
	if err != nil {
		slog.Warn("load compat playback sessions by token failed", "error", err)
		return err
	}
	defer rows.Close()
	var sessions []PlaybackSession
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			slog.Warn("scan compat playback session failed", "error", err)
			return err
		}
		var session PlaybackSession
		if err := json.Unmarshal(raw, &session); err != nil {
			slog.Warn("unmarshal compat playback session by token failed", "error", err)
			return err
		}
		sessions = append(sessions, session)
	}
	if err := rows.Err(); err != nil {
		slog.Warn("iterate compat playback sessions failed", "error", err)
		return err
	}
	if !d.applyCompatTokenSnapshot(compatToken, sessions, generation) {
		return errCompatIdentityChanged
	}
	return nil
}

func (d *DurableCompatPlaybackStore) applyCompatTokenSnapshot(
	compatToken string,
	sessions []PlaybackSession,
	generation compatCacheGeneration,
) bool {
	d.cacheMutationMu.Lock()
	defer d.cacheMutationMu.Unlock()
	if generation != d.tokenGenerationSnapshot(compatToken) {
		d.invalidateValidation("", compatToken)
		return false
	}
	preserveIDs := d.preservedSnapshotIDs(compatToken, sessions)
	affectedIDs := d.mem.replaceByCompatToken(compatToken, sessions, preserveIDs)
	for _, session := range sessions {
		if _, preserve := preserveIDs[session.ID]; preserve {
			d.clearUnpersisted(session.ID)
			continue
		}
		d.markIDValidated(session.ID)
	}
	d.markTokenValidated(compatToken)
	d.bumpCacheGenerations("", compatToken)
	for _, id := range affectedIDs {
		d.bumpCacheGenerations(id, "")
	}
	return true
}

// shouldRevalidateID and shouldRevalidateToken reserve one validation attempt
// per bounded interval. Reserving before I/O prevents concurrent segment
// requests from stampeding Postgres; failed attempts are also briefly throttled
// while callers continue from their last known-good in-memory state.
func (d *DurableCompatPlaybackStore) shouldRevalidateID(id string) bool {
	return d.shouldRevalidate(d.validatedIDs, id)
}

func (d *DurableCompatPlaybackStore) shouldRevalidateToken(compatToken string) bool {
	return d.shouldRevalidate(d.validatedTokens, compatToken)
}

func (d *DurableCompatPlaybackStore) shouldRevalidate(validated map[string]time.Time, key string) bool {
	if key == "" {
		return true
	}
	d.validationMu.Lock()
	defer d.validationMu.Unlock()
	now := d.now()
	if checkedAt, ok := validated[key]; ok {
		elapsed := now.Sub(checkedAt)
		if elapsed >= 0 && elapsed < compatCacheRevalidationInterval {
			return false
		}
	}
	d.makeValidationRoom(validated, key, now)
	validated[key] = now
	return true
}

func (d *DurableCompatPlaybackStore) markIDValidated(id string) {
	d.validationMu.Lock()
	defer d.validationMu.Unlock()
	now := d.now()
	if id != "" {
		d.makeValidationRoom(d.validatedIDs, id, now)
		d.validatedIDs[id] = now
	}
}

func (d *DurableCompatPlaybackStore) markTokenValidated(compatToken string) {
	d.validationMu.Lock()
	defer d.validationMu.Unlock()
	now := d.now()
	if compatToken != "" {
		d.makeValidationRoom(d.validatedTokens, compatToken, now)
		d.validatedTokens[compatToken] = now
	}
}

// makeValidationRoom keeps attacker-controlled missing IDs from growing the
// throttling maps without bound. Expired entries go first; at capacity an
// arbitrary old slot is reused.
func (d *DurableCompatPlaybackStore) makeValidationRoom(validated map[string]time.Time, key string, now time.Time) {
	if _, exists := validated[key]; exists || len(validated) < compatValidationCacheLimit {
		return
	}
	for candidate, checkedAt := range validated {
		if now.Sub(checkedAt) >= compatCacheRevalidationInterval {
			delete(validated, candidate)
		}
	}
	if len(validated) < compatValidationCacheLimit {
		return
	}
	for candidate := range validated {
		delete(validated, candidate)
		break
	}
}

func (d *DurableCompatPlaybackStore) invalidateValidation(id, compatToken string) {
	d.validationMu.Lock()
	defer d.validationMu.Unlock()
	delete(d.validatedIDs, id)
	if compatToken != "" {
		delete(d.validatedTokens, compatToken)
	}
}

func (d *DurableCompatPlaybackStore) markUnpersisted(id string) {
	d.validationMu.Lock()
	defer d.validationMu.Unlock()
	d.unpersistedIDs[id] = struct{}{}
}

func (d *DurableCompatPlaybackStore) clearUnpersisted(id string) {
	d.validationMu.Lock()
	defer d.validationMu.Unlock()
	delete(d.unpersistedIDs, id)
}

func (d *DurableCompatPlaybackStore) isUnpersisted(id string) bool {
	d.validationMu.Lock()
	defer d.validationMu.Unlock()
	_, ok := d.unpersistedIDs[id]
	return ok
}

func (d *DurableCompatPlaybackStore) unpersistedSnapshot() map[string]struct{} {
	d.validationMu.Lock()
	defer d.validationMu.Unlock()
	result := make(map[string]struct{}, len(d.unpersistedIDs))
	for id := range d.unpersistedIDs {
		result[id] = struct{}{}
	}
	return result
}

func (d *DurableCompatPlaybackStore) appendPendingUpdate(
	id string,
	compatToken string,
	update func(*PlaybackSession) error,
) {
	d.pendingUpdateMu.Lock()
	defer d.pendingUpdateMu.Unlock()
	d.pendingUpdateSequence++
	d.pendingUpdates[id] = append(d.pendingUpdates[id], pendingCompatPlaybackUpdate{
		sequence:    d.pendingUpdateSequence,
		compatToken: compatToken,
		apply:       update,
	})
}

func (d *DurableCompatPlaybackStore) pendingUpdatesSnapshot(id string) []pendingCompatPlaybackUpdate {
	d.pendingUpdateMu.Lock()
	defer d.pendingUpdateMu.Unlock()
	pending := d.pendingUpdates[id]
	result := make([]pendingCompatPlaybackUpdate, len(pending))
	copy(result, pending)
	return result
}

func (d *DurableCompatPlaybackStore) pendingUpdateIDsSnapshot(compatToken string) map[string]struct{} {
	d.pendingUpdateMu.Lock()
	defer d.pendingUpdateMu.Unlock()
	result := make(map[string]struct{}, len(d.pendingUpdates))
	for id, pending := range d.pendingUpdates {
		for _, update := range pending {
			if update.compatToken == compatToken {
				result[id] = struct{}{}
				break
			}
		}
	}
	return result
}

func (d *DurableCompatPlaybackStore) hasPendingUpdates(id string) bool {
	d.pendingUpdateMu.Lock()
	defer d.pendingUpdateMu.Unlock()
	return len(d.pendingUpdates[id]) > 0
}

func (d *DurableCompatPlaybackStore) consumePendingUpdates(id string, throughSequence uint64) {
	if throughSequence == 0 {
		return
	}
	d.pendingUpdateMu.Lock()
	defer d.pendingUpdateMu.Unlock()
	pending := d.pendingUpdates[id]
	firstRemaining := 0
	for firstRemaining < len(pending) && pending[firstRemaining].sequence <= throughSequence {
		firstRemaining++
	}
	if firstRemaining == len(pending) {
		delete(d.pendingUpdates, id)
		return
	}
	d.pendingUpdates[id] = pending[firstRemaining:]
}

func (d *DurableCompatPlaybackStore) clearPendingUpdates(id string) {
	d.pendingUpdateMu.Lock()
	defer d.pendingUpdateMu.Unlock()
	delete(d.pendingUpdates, id)
}

// preservedSnapshotIDs keeps uncertain local creations and monotonic local
// terminal markers from being replaced by an older DB snapshot. A marker
// alone can also lag a queued stop.
func (d *DurableCompatPlaybackStore) preservedSnapshotIDs(
	compatToken string,
	durable []PlaybackSession,
) map[string]struct{} {
	preserve := d.unpersistedSnapshot()
	pendingIDs := d.pendingUpdateIDsSnapshot(compatToken)
	durableIDs := make(map[string]struct{}, len(durable))
	durableTerminal := make(map[string]bool, len(durable))
	for _, session := range durable {
		durableIDs[session.ID] = struct{}{}
		durableTerminal[session.ID] = session.Terminal
		if session.Terminal && !d.hasPendingStopForMarker(&session) {
			delete(preserve, session.ID)
			d.clearPendingUpdates(session.ID)
		} else if _, pending := pendingIDs[session.ID]; pending {
			preserve[session.ID] = struct{}{}
		}
	}
	for id := range pendingIDs {
		if _, exists := durableIDs[id]; !exists {
			d.clearPendingUpdates(id)
		}
	}
	for id := range d.mem.terminalIDsByCompatToken(compatToken) {
		if !durableTerminal[id] {
			preserve[id] = struct{}{}
		}
	}
	return preserve
}

func (d *DurableCompatPlaybackStore) idGenerationSnapshot(id string) compatCacheGeneration {
	d.generationMu.Lock()
	defer d.generationMu.Unlock()
	generation := d.idGenerations[id]
	generation.epoch = d.generationEpoch
	return generation
}

func (d *DurableCompatPlaybackStore) tokenGenerationSnapshot(compatToken string) compatCacheGeneration {
	d.generationMu.Lock()
	defer d.generationMu.Unlock()
	generation := d.tokenGenerations[compatToken]
	generation.epoch = d.generationEpoch
	return generation
}

func (d *DurableCompatPlaybackStore) bumpCacheGenerations(id, compatToken string) {
	d.recordCacheMutation(id, compatToken, compatCacheGeneration{})
}

func (d *DurableCompatPlaybackStore) recordCacheMutation(id, compatToken string, mutation compatCacheGeneration) {
	d.generationMu.Lock()
	defer d.generationMu.Unlock()
	// Either capacity check can reset both maps. Reserve both slots before
	// recording the eviction that an in-flight lookup needs to see.
	if id != "" {
		d.makeGenerationRoomLocked(d.idGenerations, id)
	}
	if compatToken != "" {
		d.makeGenerationRoomLocked(d.tokenGenerations, compatToken)
	}
	if id != "" {
		mutation.value = d.idGenerations[id].value + 1
		d.idGenerations[id] = mutation
	}
	if compatToken != "" {
		d.tokenGenerations[compatToken] = compatCacheGeneration{
			value:   d.tokenGenerations[compatToken].value + 1,
			evicted: mutation.evicted,
		}
	}
}

// makeGenerationRoomLocked bounds tombstones without letting an in-flight
// snapshot mistake an evicted generation for its original zero value. Advancing
// the epoch invalidates every captured stamp before the maps are reset.
func (d *DurableCompatPlaybackStore) makeGenerationRoomLocked(generations map[string]compatCacheGeneration, key string) {
	if _, exists := generations[key]; exists || len(generations) < compatValidationCacheLimit {
		return
	}
	d.generationEpoch++
	clear(d.idGenerations)
	clear(d.tokenGenerations)
}

// finishCacheMutation must be deferred only while cacheMutationMu is read-held.
func (d *DurableCompatPlaybackStore) finishCacheMutation(id, compatToken string) {
	d.bumpCacheGenerations(id, compatToken)
	d.cacheMutationMu.RUnlock()
}

func (d *DurableCompatPlaybackStore) lockSessionMutation(id string) func() {
	const fnvOffset32 = uint32(2166136261)
	const fnvPrime32 = uint32(16777619)
	hash := fnvOffset32
	for i := 0; i < len(id); i++ {
		hash ^= uint32(id[i])
		hash *= fnvPrime32
	}
	lock := &d.sessionMutations[int(hash%uint32(len(d.sessionMutations)))]
	lock.Lock()
	return lock.Unlock
}

// FindUnidentifiedPlayback checks durable identities on every request so a
// cached match cannot conceal another replica's started play. Full payloads use
// the existing per-ID cache; range requests do not reload token-wide snapshots.
func (d *DurableCompatPlaybackStore) FindUnidentifiedPlayback(compatToken, routeItemID, mediaSourceID string) (*PlaybackSession, error) {
	if compatToken == "" || (routeItemID == "" && mediaSourceID == "") {
		return nil, nil
	}
	if d.pool == nil {
		return d.mem.FindUnidentifiedPlayback(compatToken, routeItemID, mediaSourceID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for range 3 {
		session, err := d.findUnidentifiedPlayback(ctx, compatToken, routeItemID, mediaSourceID)
		if !errors.Is(err, errCompatIdentityChanged) {
			return session, err
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return nil, errCompatIdentityChanged
}

var errCompatIdentityChanged = errors.New("compat playback changed during identity lookup")

// findUnidentifiedPlayback performs one identity check. Only a local generation
// change is retryable; ambiguity, pending writes, and database failures are not.
func (d *DurableCompatPlaybackStore) findUnidentifiedPlayback(ctx context.Context, compatToken, routeItemID, mediaSourceID string) (*PlaybackSession, error) {
	generation := d.tokenGenerationSnapshot(compatToken)
	report := sessionReportRequest{ItemID: routeItemID, MediaSourceID: mediaSourceID}
	// Failed local writes may hide another matching play from the SQL view.
	// Reject uncertain matches until the existing persistence repair completes.
	uncertain := d.unpersistedSnapshot()
	for id := range d.pendingUpdateIDsSnapshot(compatToken) {
		uncertain[id] = struct{}{}
	}
	for id := range uncertain {
		if local, ok := d.mem.Get(id); ok && local.CompatToken == compatToken && local.UpstreamSessionID != "" && reportMatchesPlaySession(local, report) {
			// Exercise the normal bounded repair paths so ID-less requests can
			// recover after a database outage. Reject this request even if repair
			// succeeds; the next lookup must check durable uniqueness afresh.
			d.invalidateValidation(id, "")
			_, _ = d.Get(id)
			if d.hasPendingUpdates(id) {
				_ = d.Update(id, func(*PlaybackSession) error { return nil })
			}
			return nil, errors.New("compat playback has pending persistence")
		}
	}
	rows, err := d.pool.Query(ctx, `
 SELECT id, data->>'RouteItemID',
 COALESCE(data->>'StaticSourceID', ''),
 COALESCE((data->>'UpstreamMediaFileID')::int, 0),
 ARRAY(SELECT source->>'ID' FROM jsonb_array_elements(
 CASE WHEN jsonb_typeof(data->'MediaSources') = 'array' THEN data->'MediaSources' ELSE '[]'::jsonb END
 ) source),
 ARRAY(SELECT COALESCE((source->>'FileID')::int, 0) FROM jsonb_array_elements(
 CASE WHEN jsonb_typeof(data->'MediaSources') = 'array' THEN data->'MediaSources' ELSE '[]'::jsonb END
 ) source)
 FROM jellycompat_playback_sessions
 WHERE compat_token = $1 AND expires_at > $2
 AND COALESCE(data->>'UpstreamSessionID', '') <> ''
 AND COALESCE((data->>'Terminal')::boolean, false) = false`, compatToken, d.now())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	matchedID := ""
	for rows.Next() {
		var candidate PlaybackSession
		var sourceIDs []string
		var sourceFileIDs []int
		if err := rows.Scan(&candidate.ID, &candidate.RouteItemID, &candidate.StaticSourceID, &candidate.UpstreamMediaFileID, &sourceIDs, &sourceFileIDs); err != nil {
			return nil, err
		}
		for i, id := range sourceIDs {
			fileID := 0
			if i < len(sourceFileIDs) {
				fileID = sourceFileIDs[i]
			}
			candidate.MediaSources = append(candidate.MediaSources, PlaybackMediaSource{ID: id, FileID: fileID})
		}
		if !reportMatchesPlaySession(&candidate, report) {
			continue
		}
		if matchedID != "" {
			return nil, errUnidentifiedPlaybackAmbiguous
		}
		matchedID = candidate.ID
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	if generation != d.tokenGenerationSnapshot(compatToken) {
		return nil, errCompatIdentityChanged
	}
	if matchedID == "" {
		return nil, nil
	}
	matched, ok := d.Get(matchedID)
	if !ok || matched.CompatToken != compatToken || matched.UpstreamSessionID == "" || !reportMatchesPlaySession(matched, report) {
		return nil, errors.New("compat playback changed after identity lookup")
	}
	return matched, nil
}
