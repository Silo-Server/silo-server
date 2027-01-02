package tv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
	"unique"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/idgen"
)

// Repository stores sources, channels, programs and rules, collections
// (collections.go), and each profile's favorites, hidden collections and
// collection grants (profile_state.go).
//
// An update is conditional on the revision the caller read: it writes only if
// the row still has that revision, bumps it, and otherwise answers
// ErrStaleRevision (or ErrNotFound when the row is gone).
type Repository struct {
	db querier
	// rated is shared by every Repository made of this one (WithTx).
	rated *ratedAheadHolder
}

// querier is the slice of pgx the store needs, so it runs on the pool or in a
// transaction.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	// Begin starts a transaction on the pool and a savepoint in a transaction.
	Begin(ctx context.Context) (pgx.Tx, error)
}

func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{db: pool, rated: &ratedAheadHolder{db: pool}}
}

// WithTx returns a Repository whose calls run in tx.
func (r *Repository) WithTx(tx pgx.Tx) *Repository {
	return &Repository{db: tx, rated: r.rated}
}

const channelColumns = `id, source_id, source_channel_id, number, name, callsign, enabled, present,
	tags, content_rating, artwork_ref, color, on_screen_logo, on_screen_logo_ref, guide_min_duration_seconds, source_group, revision, created_at, updated_at,
	placeholder_seconds = 0, CASE WHEN unsupported_reason = '' THEN 0 WHEN unsupported_at IS NULL THEN 9223372036854775807
		ELSE extract(epoch FROM unsupported_at)::bigint + 86400 END,
	program_kind, source_id = ANY (ARRAY(SELECT s.id FROM tv_sources s WHERE NOT s.infer_program_kinds))`

func scanChannel(row pgx.CollectableRow) (Channel, error) {
	var c Channel
	err := row.Scan(&c.ID, &c.SourceID, &c.SourceChannelID, &c.Number, &c.Name, &c.Callsign, &c.Enabled, &c.Present,
		&c.Tags, &c.ContentRating, &c.ArtworkRef, &c.Color, &c.OnScreenLogo, &c.OnScreenLogoRef, &c.GuideMinSeconds, &c.SourceGroup, &c.Revision, &c.CreatedAt, &c.UpdatedAt,
		&c.GuideBlank, &c.Unsupported, &c.ProgramKind, &c.KindsStatedOnly)
	switch {
	case c.SourceID == ScheduledSourceID:
		c.SourceGroup = ""
	case c.SourceGroup != "":
		// One string a group, not one a channel: a cached lineup of tens
		// of thousands of channels holds a few thousand names. The stored
		// text and the shown one are most often the same string.
		c.SourceGroup = unique.Make(c.SourceGroup).Value()
		c.Group = unique.Make(ViewerGroup(c.SourceGroup)).Value()
	}
	return c, err
}

// CreateChannel adds a channel to in.SourceID. An empty SourceChannelID is set
// to the new channel's id.
func (r *Repository) CreateChannel(ctx context.Context, in Channel) (Channel, error) {
	id, err := idgen.NextID()
	if err != nil {
		return Channel{}, err
	}
	sourceChannelID := in.SourceChannelID
	if sourceChannelID == "" {
		sourceChannelID = id
	}
	return queryOne(ctx, r.db, scanChannel, `
		INSERT INTO tv_channels (id, source_id, source_channel_id, number, name, callsign, enabled, present,
			tags, content_rating, artwork_ref, color, guide_min_duration_seconds, program_kind, on_screen_logo)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
		RETURNING `+channelColumns,
		id, in.SourceID, sourceChannelID, in.Number, in.Name, in.Callsign, in.Enabled, in.Present,
		textArray(in.Tags), in.ContentRating, in.ArtworkRef, in.Color, in.GuideMinSeconds, in.ProgramKind, in.OnScreenLogo)
}

func (r *Repository) GetChannel(ctx context.Context, id string) (Channel, error) {
	return queryOne(ctx, r.db, scanChannel, `SELECT `+channelColumns+` FROM tv_channels WHERE id = $1`, id)
}

// ListChannels returns the channels filter keeps, oldest first. The order is
// only stable, not a lineup order: number is a display string. EnabledOnly
// also drops the channels of a disabled source.
func (r *Repository) ListChannels(ctx context.Context, filter ChannelFilter) ([]Channel, error) {
	return queryAll(ctx, r.db, scanChannel, `
		SELECT `+channelColumns+` FROM tv_channels
		WHERE ($1 = '' OR source_id = $1)
		  AND ($4 OR id = ANY ($2))
		  AND (NOT $3 OR (enabled AND present
		       AND EXISTS (SELECT 1 FROM tv_sources s WHERE s.id = tv_channels.source_id AND s.enabled)))
		ORDER BY created_at, id`, filter.SourceID, textArray(filter.IDs), filter.EnabledOnly, filter.All)
}

// HoldSourcesOfNumberEdits takes, shared and in id order, the live sources
// of those channels (ids) whose number numbers changes, before any of the
// channels: an edit of a number waits for a refresh or a renumber of its
// source, which hold the source exclusively, so the numbers a source gives
// in list order never meet a number set by hand meanwhile. Edits that change
// no number, and scheduled channels, take nothing. The caller is in a
// transaction and edits the channels next.
func (r *Repository) HoldSourcesOfNumberEdits(ctx context.Context, ids, numbers []string) error {
	_, err := r.db.Exec(ctx, `
		SELECT s.id FROM tv_sources s
		WHERE s.id <> '`+ScheduledSourceID+`' AND s.id IN (
			SELECT c.source_id FROM tv_channels c JOIN unnest($1::text[], $2::text[]) AS m (id, number) ON c.id = m.id
			WHERE c.number IS DISTINCT FROM m.number)
		ORDER BY s.id FOR SHARE OF s`, ids, numbers)
	if err != nil {
		return storeError(err)
	}
	return nil
}

// numberModeListOrder is livetv.NumberModeListOrder, which this package
// cannot import.
const numberModeListOrder = "list_order"

// UpdateChannel writes in's editable fields if the channel still has
// in.Revision. It does not move a channel between sources.
//
// It is an administrator's edit, and for a channel of a live source it
// records what the administrator overrode: when the edit changes the name
// or the number, name_overridden or number_overridden becomes whether the
// new value differs from what the source last said (source_name,
// source_number). On a source that numbers its channels in list order, a
// number is set by hand whenever it is not empty, the source's own number
// included, and an empty one gives the channel back to list order. So a name or number an administrator sets stays through
// every refresh, a number cleared to empty stays empty, and setting a value
// back to the source's own hands it back to the source. An edit that leaves
// a value as it was leaves its flag as it was. A refresh reads the two
// flags and never writes them. A scheduled channel has no source values
// and its flags stay false.
func (r *Repository) UpdateChannel(ctx context.Context, in Channel) (Channel, error) {
	out, err := queryOne(ctx, r.db, scanChannel, `
		UPDATE tv_channels SET number = $3, name = $4, callsign = $5, enabled = $6, present = $7,
			tags = $8, content_rating = $9, artwork_ref = $10, color = $11, guide_min_duration_seconds = $12, program_kind = $13, on_screen_logo = $14, revision = revision + 1, updated_at = now(),
			name_overridden = CASE WHEN source_id = '`+ScheduledSourceID+`' THEN false
				WHEN name IS DISTINCT FROM $4 THEN $4 IS DISTINCT FROM source_name ELSE name_overridden END,
			number_overridden = CASE WHEN source_id = '`+ScheduledSourceID+`' THEN false
				WHEN number IS NOT DISTINCT FROM $3 THEN number_overridden
				WHEN (SELECT number_mode FROM tv_sources s WHERE s.id = tv_channels.source_id) = '`+numberModeListOrder+`' THEN $3 <> ''
				ELSE $3 IS DISTINCT FROM source_number END
		WHERE id = $1 AND revision = $2
		RETURNING `+channelColumns,
		in.ID, in.Revision, in.Number, in.Name, in.Callsign, in.Enabled, in.Present,
		textArray(in.Tags), in.ContentRating, in.ArtworkRef, in.Color, in.GuideMinSeconds, in.ProgramKind, in.OnScreenLogo)
	return out, r.staleOrMissing(ctx, err, `SELECT EXISTS (SELECT 1 FROM tv_channels WHERE id = $1)`, in.ID)
}

const programColumns = `id, channel_id, start_at, end_at, title, subtitle, description, season_number,
	episode_number, categories, icon_artwork_ref, rating, is_live, is_new, origin, file_id, COALESCE(release_year, 0),
	is_premiere, previously_shown, star_rating, icon_ciphertext <> '' OR has_wide_image, inferred_kind`

func scanProgram(row pgx.CollectableRow) (Program, error) {
	var p Program
	err := row.Scan(&p.ID, &p.ChannelID, &p.StartAt, &p.EndAt, &p.Title, &p.Subtitle, &p.Description, &p.SeasonNumber,
		&p.EpisodeNumber, &p.Categories, &p.IconArtworkRef, &p.Rating, &p.IsLive, &p.IsNew, &p.Origin, &p.FileID,
		&p.Year, &p.IsPremiere, &p.PreviouslyShown, &p.StarRating, &p.HasImage, &p.InferredKind)
	return p, err
}

// programDetailColumns are what only a read of one program carries.
const programDetailColumns = `credits, language, has_poster, COALESCE(to_char(release_date, 'YYYY-MM-DD'), '')`

// scanProgramDetail is scanProgram with programDetailColumns.
func scanProgramDetail(row pgx.CollectableRow) (Program, error) {
	var (
		p       Program
		credits []byte
	)
	err := row.Scan(&p.ID, &p.ChannelID, &p.StartAt, &p.EndAt, &p.Title, &p.Subtitle, &p.Description, &p.SeasonNumber,
		&p.EpisodeNumber, &p.Categories, &p.IconArtworkRef, &p.Rating, &p.IsLive, &p.IsNew, &p.Origin, &p.FileID,
		&p.Year, &p.IsPremiere, &p.PreviouslyShown, &p.StarRating, &p.HasImage, &p.InferredKind, &credits, &p.Language,
		&p.HasPoster, &p.Date)
	if err == nil && len(credits) > 0 {
		_ = json.Unmarshal(credits, &p.Credits) // the column holds what the publisher wrote
	}
	return p, err
}

// newProgramID returns the id of a new slot. It is random, unlike the
// package's other ids, which are generated in time order: a profile is shown
// the ids of the slots it may play, and ids handed out in schedule order
// would let it count the slots hidden between two it sees.
func newProgramID() string {
	return uuid.NewString()
}

// CreateProgram stores one program. Only tests call it: a guide refresh and
// a schedule build write theirs by the thousand.
func (r *Repository) CreateProgram(ctx context.Context, in Program) (Program, error) {
	return queryOne(ctx, r.db, scanProgram, `
		INSERT INTO tv_epg_programs (id, channel_id, start_at, end_at, title, subtitle, description, season_number,
			episode_number, categories, icon_artwork_ref, rating, is_live, is_new, origin, file_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
		RETURNING `+programColumns,
		newProgramID(), in.ChannelID, in.StartAt, in.EndAt, in.Title, in.Subtitle, in.Description, in.SeasonNumber,
		in.EpisodeNumber, textArray(in.Categories), in.IconArtworkRef, in.Rating, in.IsLive, in.IsNew, in.Origin, in.FileID)
}

func (r *Repository) GetProgram(ctx context.Context, id string) (Program, error) {
	return queryOne(ctx, r.db, scanProgramDetail, `
		SELECT `+programColumns+`, `+programDetailColumns+` FROM tv_epg_programs WHERE id = $1 AND origin <> 'placeholder'`, id)
}

// ListPrograms returns the slots filter keeps, by start time then channel.
func (r *Repository) ListPrograms(ctx context.Context, filter ProgramFilter) ([]Program, error) {
	return queryAll(ctx, r.db, scanProgram, `
		SELECT `+programColumns+` FROM tv_epg_programs
		WHERE ($4 OR channel_id = ANY ($1)) AND origin <> 'placeholder'
		  AND ($2::timestamptz IS NULL OR end_at > $2)
		  AND ($3::timestamptz IS NULL OR start_at < $3)
		ORDER BY start_at, channel_id`, textArray(filter.ChannelIDs), optionalTime(filter.From), optionalTime(filter.To), filter.AllChannels)
}

const ruleColumns = `channel_id, selector, ordering, seed, anchor_at, revision, built_at, built_candidates, COALESCE(continue_from_channel_id, '')`

func scanRule(row pgx.CollectableRow) (Rule, error) {
	var rule Rule
	err := row.Scan(&rule.ChannelID, &rule.Selector, &rule.Ordering, &rule.Seed, &rule.AnchorAt, &rule.Revision,
		&rule.BuiltAt, &rule.BuiltCandidates, &rule.ContinueFromChannelID)
	return rule, err
}

// CreateRule gives a channel its rule. A channel has at most one.
func (r *Repository) CreateRule(ctx context.Context, in Rule) (Rule, error) {
	return queryOne(ctx, r.db, scanRule, `
		INSERT INTO tv_virtual_rules (channel_id, selector, ordering, seed, anchor_at, continue_from_channel_id)
		VALUES ($1, $2, $3, $4, $5,
			(SELECT COALESCE(continue_from_channel_id, channel_id) FROM tv_virtual_rules WHERE channel_id = $6))
		RETURNING `+ruleColumns, in.ChannelID, selectorJSON(in.Selector), in.Ordering, in.Seed, in.AnchorAt, in.ContinueFromChannelID)
}

func (r *Repository) GetRule(ctx context.Context, channelID string) (Rule, error) {
	return queryOne(ctx, r.db, scanRule, `SELECT `+ruleColumns+` FROM tv_virtual_rules WHERE channel_id = $1`, channelID)
}

// staleOrMissing turns a conditional update that matched no row into
// ErrStaleRevision when the row still exists.
func (r *Repository) staleOrMissing(ctx context.Context, err error, existsQuery, id string) error {
	if !errors.Is(err, ErrNotFound) {
		return err
	}
	var exists bool
	if err := r.db.QueryRow(ctx, existsQuery, id).Scan(&exists); err != nil {
		return fmt.Errorf("tv: %w", err)
	}
	if exists {
		return ErrStaleRevision
	}
	return ErrNotFound
}

// inTx runs fn in a transaction of its own, or in a savepoint when the
// Repository already runs in one, so a write of several statements lands
// whole or not at all and a failure leaves the caller's transaction usable.
func (r *Repository) inTx(ctx context.Context, fn func(tx *Repository) error) error {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("tv: %w", err)
	}
	// After a commit this is a no-op.
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := fn(r.WithTx(tx)); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return storeError(err)
	}
	return nil
}

// exec runs a statement that returns no row.
func exec(ctx context.Context, db querier, query string, args ...any) error {
	if _, err := db.Exec(ctx, query, args...); err != nil {
		return storeError(err)
	}
	return nil
}

func queryOne[T any](ctx context.Context, db querier, scan pgx.RowToFunc[T], query string, args ...any) (T, error) {
	rows, _ := db.Query(ctx, query, args...)
	out, err := pgx.CollectExactlyOneRow(rows, scan)
	if err != nil {
		var zero T
		return zero, storeError(err)
	}
	return out, nil
}

func queryAll[T any](ctx context.Context, db querier, scan pgx.RowToFunc[T], query string, args ...any) ([]T, error) {
	rows, _ := db.Query(ctx, query, args...)
	out, err := pgx.CollectRows(rows, scan)
	if err != nil {
		return nil, storeError(err)
	}
	return out, nil
}

// storeError maps what PostgreSQL refused onto the package's errors.
func storeError(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23505": // unique_violation
			return fmt.Errorf("%w: %s", ErrConflict, pgErr.ConstraintName)
		case "23503", "23514": // foreign_key_violation, check_violation
			return fmt.Errorf("%w: %s", ErrInvalidInput, pgErr.ConstraintName)
		case "22P02", "22021": // invalid_text_representation (malformed selector), character_not_in_repertoire (NUL byte)
			return fmt.Errorf("%w: %s", ErrInvalidInput, pgErr.Message)
		}
	}
	return fmt.Errorf("tv: %w", err)
}

// textArray stores a nil slice as an empty array; the columns are NOT NULL.
func textArray(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

func selectorJSON(selector json.RawMessage) json.RawMessage {
	if len(selector) == 0 {
		return json.RawMessage(`{}`)
	}
	return selector
}

func optionalTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}
