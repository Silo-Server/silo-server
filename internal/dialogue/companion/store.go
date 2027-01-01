// Package companion writes and stores the Watch Companion's recaps. A recap is
// derived from a title's dialogue and rebuilt on demand, so every row has a
// claim that one run at a time holds, a fingerprint of what it was written from,
// and a cooldown after a failed write.
package companion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// ClaimLease is how long a claim holds without renewal. The run that holds
	// it renews before each send, so a run that outlasts one lease keeps it.
	ClaimLease = 2 * time.Minute
	// FailureCooldown is how long a failed write keeps every node from trying
	// again.
	FailureCooldown = 15 * time.Minute
	// lastErrorBytes caps the failure text a row keeps.
	lastErrorBytes = 500
)

// State is a row as a reader sees it.
type State string

const (
	// StateNotStarted is no row, a row whose inputs changed since it was
	// written, a failure whose cooldown ended, and a claim whose lease ended.
	StateNotStarted State = "not_started"
	StateWriting    State = "writing"
	StateComplete   State = "complete"
	StateFailed     State = "failed"
)

// Kind is the kind of a recap.
type Kind string

const (
	KindPreviously Kind = "previously"
	KindLastSeason Kind = "last_season"
	KindSoFar      Kind = "so_far"
)

// Key names one row. DigestKey, RecapKey, TranslationKey and
// DigestTranslationKey are its only implementations.
type Key interface {
	ref() (ref, error)
}

// DigestKey names the digest of one media file in one recap language.
// Fingerprint is what the caller's current inputs hash to; "" means the
// inputs are not known yet, which no stored row matches.
type DigestKey struct {
	MediaFileID int
	Language    string
	Fingerprint string
}

// RecapKey names one recap. The anchor depends on Kind: EpisodeID for
// KindPreviously, SeasonID for KindLastSeason, MediaFileID and PointSeconds
// for KindSoFar. Fingerprint is as for DigestKey.
type RecapKey struct {
	Kind         Kind
	EpisodeID    string
	SeasonID     string
	MediaFileID  int
	PointSeconds int
	Language     string
	SourceKey    string
	Fingerprint  string
}

// TranslationKey names the translation of one recap into one app language.
// RecapRevision is the revision of the recap the caller is translating or
// serving; a translation of another revision is stale.
type TranslationKey struct {
	RecapID       int64
	Language      string
	RecapRevision int64
}

// DigestTranslationKey names the translation of the digest of one media file in
// one recap language into the app language Target. Fingerprint is the digest's
// as the caller read it; a translation of a digest written since is stale.
type DigestTranslationKey struct {
	MediaFileID int
	Language    string
	Target      string
	Fingerprint string
}

// Row is a stored row as a reader sees it.
type Row struct {
	State State
	// ID is a recap's id, for its TranslationKey. Revision is a recap's
	// revision, or the recap revision a translation was written for.
	ID, Revision int64
	// PointSeconds is the point of a "so far" recap.
	PointSeconds int
	// Payload is the stored JSON of a complete row: a digest's events, or a
	// recap's or translation's bullets.
	Payload json.RawMessage
	Model   string
	// RetryIn is what is left of a failed row's cooldown on the database's
	// clock.
	RetryIn time.Duration
}

// Result is what a run found. Fingerprint is the hash of the inputs it was
// written from; a translation has none.
type Result struct {
	Fingerprint string
	Payload     json.RawMessage
	Model       string
}

// table is what differs between the four tables, which share one life cycle.
type table struct {
	name string
	// fresh is the column a complete row must match to be current: the
	// fingerprint, or for a translation the recap revision.
	fresh         string
	fingerprinted bool
	// textual is set when fresh holds text a claim inserts, not a revision.
	textual bool
	// payload is the jsonb column the result goes in; id and revision are SQL
	// expressions for what Row reports.
	payload, id, revision string
	// reset is what a claim clears of the row's previous result. onComplete
	// is what a completion sets besides the result, and guard what else it
	// needs to hold.
	reset, onComplete, guard string
}

// noID is the SQL for a row with no id or revision of its own to report.
const noID = "0::bigint"

var (
	digests = table{name: "dialogue_digests", fresh: "fingerprint", fingerprinted: true,
		payload: "events", id: noID, revision: noID,
		reset: "fingerprint = NULL, events = NULL"}
	recaps = table{name: "dialogue_recaps", fresh: "fingerprint", fingerprinted: true,
		payload: "bullets", id: "id", revision: "revision",
		reset: "fingerprint = NULL, bullets = NULL", onComplete: "revision = revision + 1"}
	translations = table{name: "dialogue_recap_translations", fresh: "recap_revision",
		payload: "bullets", id: noID, revision: "recap_revision",
		reset: "recap_revision = EXCLUDED.recap_revision, bullets = NULL",
		guard: " AND recap_revision = (SELECT revision FROM dialogue_recaps WHERE id = recap_id)"}
	digestTranslations = table{name: "dialogue_digest_translations", fresh: "fingerprint", textual: true,
		payload: "events", id: noID, revision: noID,
		reset: "fingerprint = EXCLUDED.fingerprint, events = NULL",
		guard: ` AND fingerprint = (SELECT d.fingerprint FROM dialogue_digests d
			WHERE d.media_file_id = dialogue_digest_translations.media_file_id AND d.language = dialogue_digest_translations.language)`}
)

// current is the SQL for the value a complete row is compared with, from the
// parameter holding it. An empty fingerprint is NULL: nothing matches it.
func (t table) current(param string) string {
	if t.fingerprinted || t.textual {
		return "NULLIF(" + param + "::text, '')"
	}
	return param + "::bigint"
}

// ref is one row's address: where(first) selects it with placeholders
// numbered from first and args as their values; columns and values are what a
// claim inserts, and conflict is its unique index; current is what a complete
// row must match to be current.
type ref struct {
	table    table
	where    func(first int) string
	args     []any
	columns  string
	values   []any
	conflict string
	current  any
}

func ph(n int) string { return "$" + strconv.Itoa(n) }

func (k DigestKey) ref() (ref, error) {
	return ref{
		table: digests,
		where: func(n int) string {
			return "media_file_id = " + ph(n) + " AND language = " + ph(n+1)
		},
		args:     []any{k.MediaFileID, k.Language},
		columns:  "media_file_id, language",
		values:   []any{k.MediaFileID, k.Language},
		conflict: "(media_file_id, language)",
		current:  k.Fingerprint,
	}, nil
}

func (k RecapKey) ref() (ref, error) {
	r := ref{table: recaps, columns: "kind, episode_id, season_id, media_file_id, point_seconds, language, source_key", current: k.Fingerprint}
	switch k.Kind {
	case KindPreviously:
		r.where = func(n int) string {
			return "kind = 'previously' AND episode_id = " + ph(n) + " AND language = " + ph(n+1) + " AND source_key = " + ph(n+2)
		}
		r.args = []any{k.EpisodeID, k.Language, k.SourceKey}
		r.values = []any{string(k.Kind), k.EpisodeID, nil, nil, nil, k.Language, k.SourceKey}
		r.conflict = "(episode_id, language, source_key) WHERE episode_id IS NOT NULL"
	case KindLastSeason:
		r.where = func(n int) string {
			return "kind = 'last_season' AND season_id = " + ph(n) + " AND language = " + ph(n+1) + " AND source_key = " + ph(n+2)
		}
		r.args = []any{k.SeasonID, k.Language, k.SourceKey}
		r.values = []any{string(k.Kind), nil, k.SeasonID, nil, nil, k.Language, k.SourceKey}
		r.conflict = "(season_id, language, source_key) WHERE season_id IS NOT NULL"
	case KindSoFar:
		r.where = func(n int) string {
			return "kind = 'so_far' AND media_file_id = " + ph(n) + " AND language = " + ph(n+1) +
				" AND source_key = " + ph(n+2) + " AND point_seconds = " + ph(n+3)
		}
		r.args = []any{k.MediaFileID, k.Language, k.SourceKey, k.PointSeconds}
		r.values = []any{string(k.Kind), nil, nil, k.MediaFileID, k.PointSeconds, k.Language, k.SourceKey}
		r.conflict = "(media_file_id, language, source_key, point_seconds) WHERE media_file_id IS NOT NULL"
	default:
		return ref{}, fmt.Errorf("recap kind %q is not previously, last_season or so_far", k.Kind)
	}
	return r, nil
}

func (k TranslationKey) ref() (ref, error) {
	return ref{
		table: translations,
		where: func(n int) string {
			return "recap_id = " + ph(n) + " AND language = " + ph(n+1)
		},
		args:     []any{k.RecapID, k.Language},
		columns:  "recap_id, language, recap_revision",
		values:   []any{k.RecapID, k.Language, k.RecapRevision},
		conflict: "(recap_id, language)",
		current:  k.RecapRevision,
	}, nil
}

func (k DigestTranslationKey) ref() (ref, error) {
	return ref{
		table: digestTranslations,
		where: func(n int) string {
			return "media_file_id = " + ph(n) + " AND language = " + ph(n+1) + " AND target = " + ph(n+2)
		},
		args:     []any{k.MediaFileID, k.Language, k.Target},
		columns:  "media_file_id, language, target, fingerprint",
		values:   []any{k.MediaFileID, k.Language, k.Target, k.Fingerprint},
		conflict: "(media_file_id, language, target)",
		current:  k.Fingerprint,
	}, nil
}

// heldBy is the part of every write after the claim: only the run that holds
// the row's claim ($1) writes it.
const heldBy = ` AND status = 'writing' AND claimed_by = $1`

// Store reads and writes dialogue_digests, dialogue_recaps and their
// translations. Every comparison against a lease or a cooldown
// uses Postgres's clock, never a node's.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore returns a Store backed by pool.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// Age is how long ago at was by Postgres's clock.
func (s *Store) Age(ctx context.Context, at time.Time) (time.Duration, error) {
	var seconds float64
	err := s.pool.QueryRow(ctx, `SELECT extract(epoch FROM now() - $1::timestamptz)::float8`, at).Scan(&seconds)
	if err != nil {
		return 0, fmt.Errorf("read the database clock: %w", err)
	}
	return time.Duration(seconds * float64(time.Second)), nil
}

// Claim is one run's hold on one row. Every write of the row goes through it,
// and a write after another run took the row over changes nothing: the holder
// is a value of this run alone, so two runs of one node cannot write each
// other's row.
type Claim struct {
	store  *Store
	ref    ref
	holder string
}

// Claim takes the row of key for a run on node and reports whether it won.
// One statement decides: it inserts the row, or takes an existing one that
// nothing holds or needs: a complete row whose fingerprint (or, for a
// translation, recap revision) differs from the key's, a failed row whose
// cooldown has ended, and a row whose lease has ended. A current complete row,
// a live lease and a cooldown refuse it. The lease runs ClaimLease from the
// database's now(); taking a row clears its previous result and keeps its
// revision and failure count.
func (s *Store) Claim(ctx context.Context, key Key, node string) (*Claim, bool, error) {
	r, err := key.ref()
	if err != nil {
		return nil, false, err
	}
	holder := node + "/" + uuid.NewString()
	args := append([]any{holder, ClaimLease.Seconds(), r.current}, r.values...)
	var won int
	err = s.pool.QueryRow(ctx, claimSQL(r), args...).Scan(&won)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("claim %s: %w", r.table.name, err)
	}
	return &Claim{store: s, ref: r, holder: holder}, true, nil
}

func claimSQL(r ref) string {
	t := r.table
	values := make([]string, len(r.values))
	for i := range values {
		values[i] = ph(4 + i)
	}
	return `INSERT INTO ` + t.name + ` AS t (` + r.columns + `, status, claimed_by, claim_expires_at, updated_at)
		VALUES (` + strings.Join(values, ", ") + `, 'writing', $1, now() + make_interval(secs => $2::float8), now())
		ON CONFLICT ` + r.conflict + ` DO UPDATE SET
		       status = 'writing', ` + t.reset + `, model = NULL, retry_after = NULL,
		       claimed_by = EXCLUDED.claimed_by, claim_expires_at = EXCLUDED.claim_expires_at, updated_at = now()
		WHERE ` + claimable(t) + `
		RETURNING 1`
}

// claimable is the WHERE of a claim's takeover of an existing row.
func claimable(t table) string {
	return `(t.status = 'complete' AND t.` + t.fresh + ` IS DISTINCT FROM ` + t.current("$3") + `)
		    OR (t.status = 'failed' AND t.retry_after <= now())
		    OR (t.status = 'writing' AND t.claim_expires_at <= now())`
}

// Renew extends the lease to ClaimLease from now and reports whether this run
// still holds the claim. A run that gets false stops before its next send.
func (c *Claim) Renew(ctx context.Context) (bool, error) {
	tag, err := c.store.pool.Exec(ctx, `UPDATE `+c.ref.table.name+`
		SET claim_expires_at = now() + make_interval(secs => $2::float8), updated_at = now()
		WHERE `+c.ref.where(3)+heldBy,
		append([]any{c.holder, ClaimLease.Seconds()}, c.ref.args...)...)
	if err != nil {
		return false, fmt.Errorf("renew %s: %w", c.ref.table.name, err)
	}
	return tag.RowsAffected() == 1, nil
}

// Release gives the claim up without a failure: the row goes, so the next
// reader sees it not started and the next run claims it at once with no
// cooldown. A consent stop, a full node queue and a busy transcript queue end
// this way. After another run took the row over, it changes nothing.
func (c *Claim) Release(ctx context.Context) error {
	_, err := c.store.pool.Exec(ctx, `DELETE FROM `+c.ref.table.name+`
		WHERE `+c.ref.where(2)+heldBy,
		append([]any{c.holder}, c.ref.args...)...)
	if err != nil {
		return fmt.Errorf("release %s: %w", c.ref.table.name, err)
	}
	return nil
}

// Fail records a failed write, starts the FailureCooldown and ends the claim.
// It reports whether this run held the claim: after another run took the row
// over, it changes nothing.
func (c *Claim) Fail(ctx context.Context, cause error) (bool, error) {
	msg := cause.Error()
	if len(msg) > lastErrorBytes {
		msg = msg[:lastErrorBytes]
	}
	msg = strings.ToValidUTF8(msg, "")
	tag, err := c.store.pool.Exec(ctx, `UPDATE `+c.ref.table.name+` SET
		       status = 'failed', failure_count = failure_count + 1, last_error = $2,
		       retry_after = now() + make_interval(secs => $3::float8),
		       claimed_by = NULL, claim_expires_at = NULL, updated_at = now()
		WHERE `+c.ref.where(4)+heldBy,
		append([]any{c.holder, msg, FailureCooldown.Seconds()}, c.ref.args...)...)
	if err != nil {
		return false, fmt.Errorf("record failure of %s: %w", c.ref.table.name, err)
	}
	return tag.RowsAffected() == 1, nil
}

// Complete stores the result and ends the claim, and reports whether it
// wrote. It writes only while this run holds the claim, so a run that lost its
// lease writes nothing. A recap's revision goes up by one. A translation also
// needs its recap to be at the revision it was claimed for; after the recap
// was rewritten it writes nothing.
func (c *Claim) Complete(ctx context.Context, res Result) (bool, error) {
	t := c.ref.table
	set := t.payload + ` = $2::jsonb, model = $3`
	args := []any{c.holder, []byte(res.Payload), res.Model}
	if t.fingerprinted {
		if res.Fingerprint == "" {
			return false, fmt.Errorf("complete %s: no fingerprint", t.name)
		}
		set += `, fingerprint = $4`
		args = append(args, res.Fingerprint)
	}
	if t.onComplete != "" {
		set += ", " + t.onComplete
	}
	tag, err := c.store.pool.Exec(ctx, `UPDATE `+t.name+` SET status = 'complete', `+set+`,
		       failure_count = 0, last_error = NULL, retry_after = NULL,
		       claimed_by = NULL, claim_expires_at = NULL, updated_at = now()
		WHERE `+c.ref.where(len(args)+1)+heldBy+t.guard,
		append(args, c.ref.args...)...)
	if err != nil {
		return false, fmt.Errorf("complete %s: %w", t.name, err)
	}
	return tag.RowsAffected() == 1, nil
}

// Read returns the row of key as a reader sees it. A complete row is served
// only while its fingerprint (for a translation, its recap revision) equals
// the key's; a row that does not match, a claim whose lease ended and a failure
// whose cooldown ended read as not started.
func (s *Store) Read(ctx context.Context, key Key) (Row, error) {
	r, err := key.ref()
	if err != nil {
		return Row{}, err
	}
	t := r.table
	var (
		row     Row
		state   string
		payload []byte
		retry   float64
	)
	err = s.pool.QueryRow(ctx, `SELECT CASE
			WHEN status = 'complete' AND `+t.fresh+` = `+t.current("$1")+` THEN 'complete'
			WHEN status = 'writing' AND claim_expires_at > now() THEN 'writing'
			WHEN status = 'failed' AND retry_after > now() THEN 'failed'
			ELSE 'not_started' END,
		       `+t.id+`, `+t.revision+`, `+t.payload+`, coalesce(model, ''),
		       greatest(extract(epoch FROM retry_after - now()), 0)::float8
		FROM `+t.name+`
		WHERE `+r.where(2),
		append([]any{r.current}, r.args...)...).Scan(&state, &row.ID, &row.Revision, &payload, &row.Model, &retry)
	if errors.Is(err, pgx.ErrNoRows) {
		return Row{State: StateNotStarted}, nil
	}
	if err != nil {
		return Row{}, fmt.Errorf("read %s: %w", t.name, err)
	}
	row.State = State(state)
	if row.State == StateComplete {
		row.Payload = payload
	}
	if row.State == StateFailed {
		row.RetryIn = time.Duration(retry * float64(time.Second))
	}
	return row, nil
}

// ReadDigests returns the events of each key's digest, by file ID, in one
// query. A digest is returned only while it is complete and its fingerprint
// equals the key's, as Read serves it.
func (s *Store) ReadDigests(ctx context.Context, keys []DigestKey) (map[int][]DigestEvent, error) {
	ids := make([]int, len(keys))
	languages := make([]string, len(keys))
	fingerprints := make([]string, len(keys))
	for i, k := range keys {
		ids[i], languages[i], fingerprints[i] = k.MediaFileID, k.Language, k.Fingerprint
	}
	rows, err := s.pool.Query(ctx, `SELECT d.media_file_id, d.events
		FROM unnest($1::bigint[], $2::text[], $3::text[]) AS k(media_file_id, language, fingerprint)
		JOIN dialogue_digests d
		  ON d.media_file_id = k.media_file_id AND d.language = k.language AND d.fingerprint = k.fingerprint
		WHERE d.status = 'complete'`, ids, languages, fingerprints)
	if err != nil {
		return nil, fmt.Errorf("read dialogue digests: %w", err)
	}
	defer rows.Close()
	out := map[int][]DigestEvent{}
	for rows.Next() {
		var (
			id      int
			payload []byte
		)
		if err := rows.Scan(&id, &payload); err != nil {
			return nil, fmt.Errorf("scan dialogue digest: %w", err)
		}
		var events []DigestEvent
		if err := json.Unmarshal(payload, &events); err != nil {
			return nil, fmt.Errorf("decode stored digest of file %d: %w", id, err)
		}
		out[id] = events
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read dialogue digests: %w", err)
	}
	return out, nil
}

// NearestSoFar returns the complete "so far" recap of key's file, language and
// source key whose fingerprint equals key's and whose point is the latest one
// at or before key.PointSeconds. It reports false when there is none.
func (s *Store) NearestSoFar(ctx context.Context, key RecapKey) (Row, bool, error) {
	if key.Kind != KindSoFar {
		return Row{}, false, fmt.Errorf("nearest earlier point of a %q recap", key.Kind)
	}
	row := Row{State: StateComplete}
	var payload []byte
	err := s.pool.QueryRow(ctx, `SELECT id, revision, point_seconds, bullets, coalesce(model, '')
		FROM dialogue_recaps
		WHERE kind = 'so_far' AND media_file_id = $1 AND language = $2 AND source_key = $3
		  AND status = 'complete' AND fingerprint = NULLIF($4::text, '') AND point_seconds <= $5
		ORDER BY point_seconds DESC
		LIMIT 1`,
		key.MediaFileID, key.Language, key.SourceKey, key.Fingerprint, key.PointSeconds,
	).Scan(&row.ID, &row.Revision, &row.PointSeconds, &payload, &row.Model)
	if errors.Is(err, pgx.ErrNoRows) {
		return Row{}, false, nil
	}
	if err != nil {
		return Row{}, false, fmt.Errorf("read nearest earlier so-far recap of file %d: %w", key.MediaFileID, err)
	}
	row.Payload = payload
	return row, true, nil
}
