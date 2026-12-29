package epg

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/internal/channelrow"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// Bounds of what an administrator gives a guide source.
const (
	maxNameRunes       = 200
	minRefreshInterval = 15 * time.Minute
	maxRefreshInterval = 7 * 24 * time.Hour
	minPlaceholder     = time.Minute
	maxPlaceholder     = 24 * time.Hour
)

// Store keeps the guide sources (livetv.GuideStore) on PostgreSQL: tv_epg_sources,
// tv_epg_source_channels and the guide columns of tv_channels. A source's
// config and each guide channel's icon are stored encrypted under
// secret.RowAAD of their table, column and row.
//
// Locks, in the one order every write takes them so no two writes wait on
// each other in a circle: the live sources a scope names, a guide source's
// row, then a channel's row.
type Store struct {
	pool   *pgxpool.Pool
	cipher *secret.Cipher
	// Now is the store's clock; time.Now unless a test sets it.
	Now func() time.Time
}

var _ livetv.GuideStore = (*Store)(nil)

// NewStore keeps guide sources in pool. cipher encrypts their configs.
func NewStore(pool *pgxpool.Pool, cipher *secret.Cipher) *Store {
	return &Store{pool: pool, cipher: cipher, Now: time.Now}
}

// fieldName is the member of a guide source a name refusal names.
const fieldName = "name"

func (s *Store) now() time.Time { return s.Now().UTC().Truncate(time.Second) }

const (
	configTable  = "tv_epg_sources"
	configColumn = "config_ciphertext"
	iconTable    = "tv_epg_source_channels"
	iconColumn   = "icon_ciphertext"
)

const sourceColumns = `id, name, enabled, config_ciphertext <> '', config_generation, published_generation,
	refresh_interval_seconds, status, status_code, last_refresh_at, channel_count, program_count, revision, created_at, updated_at,
	held_channels, held_programs, held_since, channels_generation, last_success_at, failing_since, consecutive_failures,
	early_refresh_at, listings_until, early_idle_at, channels_lost, channels_gained, scope = 'sources', ` + scopeSourcesColumn

// scopeSourcesColumn is GuideScope.SourceIDs of a row of tv_epg_sources, in
// the order livetv.GuideScope.Checked gives them.
const scopeSourcesColumn = `ARRAY(SELECT l.source_id FROM tv_epg_source_scope l WHERE l.epg_source_id = tv_epg_sources.id ORDER BY l.source_id COLLATE "C")`

func scanSource(row pgx.CollectableRow) (livetv.GuideSource, error) {
	var (
		s         livetv.GuideSource
		interval  int
		status    string
		held      livetv.HeldRefresh
		heldSince *time.Time
	)
	err := row.Scan(&s.ID, &s.Name, &s.Enabled, &s.ConfigPresent, &s.ConfigGeneration, &s.PublishedGeneration,
		&interval, &status, &s.StatusCode, &s.LastRefreshAt, &s.ChannelCount, &s.ProgramCount, &s.Revision, &s.CreatedAt, &s.UpdatedAt,
		&held.Channels, &held.Programs, &heldSince, &s.ChannelsGeneration, &s.LastSuccessAt, &s.FailingSince, &s.Failures,
		&s.EarlyRefreshAt, &s.ListingsUntil, &s.EarlyIdleAt, &s.ChannelsLost, &s.ChannelsGained,
		&s.Scope.Limited, &s.Scope.SourceIDs)
	s.RefreshInterval, s.Status = time.Duration(interval)*time.Second, livetv.SourceStatus(status)
	if s.Status == livetv.SourceHeld && heldSince != nil {
		held.Since = *heldSince
		s.Held = &held
	}
	return s, err
}

func (s *Store) ListGuideSources(ctx context.Context) ([]livetv.GuideSource, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+sourceColumns+` FROM tv_epg_sources ORDER BY created_at, id`)
	if err != nil {
		return nil, storeError(err)
	}
	sources, err := pgx.CollectRows(rows, scanSource)
	for i := range sources {
		s.describeAddress(ctx, &sources[i])
	}
	return sources, storeError(err)
}

func (s *Store) GetGuideSource(ctx context.Context, id string) (livetv.GuideSource, error) {
	source, err := getSource(ctx, s.pool, id, "")
	if err == nil {
		s.describeAddress(ctx, &source)
	}
	return source, err
}

// describeAddress sets what an administrator may read of a source's stored
// address: AddressOrigin or AddressFile, and MissingFile on a source whose
// file was not found. An address that cannot be read sets none.
func (s *Store) describeAddress(ctx context.Context, source *livetv.GuideSource) {
	if !source.ConfigPresent {
		return
	}
	config, _, err := s.Config(ctx, source.ID)
	if err != nil {
		return
	}
	source.AddressOrigin, source.AddressFile = livetv.AddressOrigin(config.Location.URL), config.Location.File
	if source.Status == livetv.SourceFailed && source.StatusCode == livetv.FailureFileNotFound {
		source.MissingFile = source.AddressFile
	}
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func getSource(ctx context.Context, db querier, id, lock string) (livetv.GuideSource, error) {
	rows, err := db.Query(ctx, `SELECT `+sourceColumns+` FROM tv_epg_sources WHERE id = $1 `+lock, id)
	if err != nil {
		return livetv.GuideSource{}, storeError(err)
	}
	source, err := pgx.CollectExactlyOneRow(rows, scanSource)
	return source, storeError(err)
}

func (s *Store) CreateGuideSource(ctx context.Context, edit livetv.GuideSourceEdit) (livetv.GuideSource, error) {
	if edit.Name == nil {
		return livetv.GuideSource{}, &livetv.FieldError{Field: fieldName, Detail: "a guide source needs a name"}
	}
	if err := validateEdit(&edit); err != nil {
		return livetv.GuideSource{}, err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return livetv.GuideSource{}, fmt.Errorf("epg: new guide source id: %w", err)
	}
	var (
		created livetv.GuideSource
		audit   *auditmutation.Entry
	)
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// The acting accounts before any row, as every audited write locks
		// them; then one count at a time, so two creates cannot both be the
		// tenth.
		if err := auditmutation.LockActors(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('tv-guide-sources', 0))`); err != nil {
			return err
		}
		if err := lockScope(ctx, tx, edit.Scope); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM tv_epg_sources`).Scan(&count); err != nil {
			return err
		}
		if count >= livetv.MaxGuideSources {
			return livetv.ErrLimitReached
		}
		ciphertext, generation, err := s.sealConfig(id.String(), edit.Config, 0)
		if err != nil {
			return err
		}
		interval := livetv.DefaultGuideRefresh
		if edit.RefreshInterval != nil {
			interval = *edit.RefreshInterval
		}
		enabled := edit.Enabled != nil && *edit.Enabled
		rows, err := tx.Query(ctx, `
			INSERT INTO tv_epg_sources (id, name, enabled, config_ciphertext, config_generation, refresh_interval_seconds)
			VALUES ($1, $2, $3, $4, $5, $6) RETURNING `+sourceColumns,
			id.String(), strings.TrimSpace(*edit.Name), enabled, ciphertext, generation, int(interval/time.Second))
		if err != nil {
			return err
		}
		if created, err = pgx.CollectExactlyOneRow(rows, scanSource); err != nil {
			return err
		}
		if edit.Scope != nil {
			if err := writeScope(ctx, tx, created.ID, *edit.Scope); err != nil {
				return err
			}
			created.Scope = *edit.Scope
		}
		audit, err = livetv.RecordGuideSource(ctx, tx, nil, &created)
		return err
	})
	if err != nil {
		return livetv.GuideSource{}, storeError(err)
	}
	publishAudit(ctx, audit)
	s.describeAddress(ctx, &created)
	return created, nil
}

// publishAudit publishes an audit row once the write that recorded it has
// committed.
func publishAudit(ctx context.Context, entry *auditmutation.Entry) {
	if entry != nil {
		auditmutation.CommitMutation(ctx, entry)
	}
}

func (s *Store) UpdateGuideSource(ctx context.Context, id string, revision int64, edit livetv.GuideSourceEdit) (livetv.GuideSource, error) {
	updated, _, err := s.UpdateGuideSourceScope(ctx, id, revision, edit)
	return updated, err
}

// UpdateGuideSourceScope is UpdateGuideSource that also answers what the edit
// changed for the channels and the other guide sources.
func (s *Store) UpdateGuideSourceScope(ctx context.Context, id string, revision int64, edit livetv.GuideSourceEdit) (livetv.GuideSource, ScopeChange, error) {
	if err := validateEdit(&edit); err != nil {
		return livetv.GuideSource{}, ScopeChange{}, err
	}
	var (
		updated livetv.GuideSource
		change  ScopeChange
		audit   *auditmutation.Entry
	)
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := auditmutation.LockActors(ctx, tx); err != nil {
			return err
		}
		if err := lockScope(ctx, tx, edit.Scope); err != nil {
			return err
		}
		current, err := getSource(ctx, tx, id, "FOR UPDATE")
		if err != nil {
			return err
		}
		if current.Revision != revision {
			return livetv.ErrStale
		}
		if edit.Scope != nil {
			if change, err = s.changeScope(ctx, tx, id, current.Scope, *edit.Scope); err != nil {
				return err
			}
		}
		if after := cmp.Or(edit.Scope, &current.Scope); current.Enabled && edit.Enabled != nil && !*edit.Enabled && after.Limited {
			// Off, it goes first for none, and others may take what it has.
			change.Freed = compact(slices.Concat(change.Freed, after.SourceIDs))
		}
		name, enabled, interval := current.Name, current.Enabled, current.RefreshInterval
		if edit.Name != nil {
			name = strings.TrimSpace(*edit.Name)
		}
		if edit.Enabled != nil {
			enabled = *edit.Enabled
		}
		if edit.RefreshInterval != nil {
			interval = *edit.RefreshInterval
		}
		config := `config_ciphertext`
		args := []any{id, name, enabled, int(interval / time.Second)}
		if edit.Config != nil {
			ciphertext, generation, err := s.sealConfig(id, edit.Config, current.ConfigGeneration)
			if err != nil {
				return err
			}
			// What the old address answered says nothing of the new one.
			config = `$5, config_generation = $6, status = 'never_refreshed', status_code = '', last_refresh_at = NULL,
				failing_since = NULL, consecutive_failures = 0, early_refresh_at = NULL, listings_until = NULL, early_idle_at = NULL,
				held_channels = 0, held_programs = 0, held_since = NULL`
			args = append(args, ciphertext, generation)
		}
		rows, err := tx.Query(ctx, `
			UPDATE tv_epg_sources SET name = $2, enabled = $3, refresh_interval_seconds = $4, config_ciphertext = `+config+`,
				revision = revision + 1, updated_at = now()
			WHERE id = $1 RETURNING `+sourceColumns, args...)
		if err != nil {
			return err
		}
		if updated, err = pgx.CollectExactlyOneRow(rows, scanSource); err != nil {
			return err
		}
		audit, err = livetv.RecordGuideSource(ctx, tx, &current, &updated)
		return err
	})
	if err != nil {
		return livetv.GuideSource{}, ScopeChange{}, storeError(err)
	}
	publishAudit(ctx, audit)
	s.describeAddress(ctx, &updated)
	return updated, change, nil
}

// DeleteGuideSourceChannels deletes a guide source and its programs, and
// answers the channels it fed: those mapped to it, whose overrides fall
// back to none with the rest, and those that still carried a program of it.
func (s *Store) DeleteGuideSourceChannels(ctx context.Context, id string, revision int64) ([]string, error) {
	var (
		channels []string
		audit    *auditmutation.Entry
	)
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := auditmutation.LockActors(ctx, tx); err != nil {
			return err
		}
		current, err := getSource(ctx, tx, id, "FOR UPDATE")
		if err != nil {
			return err
		}
		if current.Revision != revision {
			return livetv.ErrStale
		}
		// Every channel the source fed: those mapped to it, and those an
		// administrator mapped away that still carry a program of it on
		// air. They are taken in id order, as every writer of several
		// channels takes them, so this delete waits its turn rather than
		// deadlocking with another.
		rows, err := tx.Query(ctx, `
			SELECT id FROM tv_channels
			WHERE guide_source_id = $1 OR id IN (SELECT channel_id FROM tv_epg_programs WHERE epg_source_id = $1)
			ORDER BY id FOR UPDATE`, id)
		if err != nil {
			return err
		}
		if channels, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE tv_channels SET guide_source_id = NULL, guide_channel_key = '', guide_match = 'none',
				revision = revision + 1, updated_at = now()
			WHERE guide_source_id = $1`, id); err != nil {
			return err
		}
		// Its programs go with it, by cascade.
		if _, err := tx.Exec(ctx, `DELETE FROM tv_epg_sources WHERE id = $1`, id); err != nil {
			return err
		}
		audit, err = livetv.RecordGuideSource(ctx, tx, &current, nil)
		return err
	})
	if err != nil {
		return nil, storeError(err)
	}
	publishAudit(ctx, audit)
	return channels, nil
}

// storedConfig is a GuideSourceConfig as it is encrypted. Secret encodes
// as its redaction, so the text is copied out here, and only here.
type storedConfig struct {
	URL          string            `json:"url,omitempty"`
	File         string            `json:"file,omitempty"`
	Headers      map[string]string `json:"headers,omitempty"`
	AllowPrivate bool              `json:"allow_private,omitempty"`
}

// sealConfig encrypts config for the source id, and answers its generation:
// one past current, or 0 and nothing for no config.
func (s *Store) sealConfig(id string, config *livetv.GuideSourceConfig, current int64) (string, int64, error) {
	if config == nil {
		return "", current, nil
	}
	if s.cipher == nil {
		return "", 0, errors.New("epg: no cipher to store a guide source's address")
	}
	stored := storedConfig{URL: config.Location.URL.Reveal(), File: strings.TrimSpace(config.Location.File), AllowPrivate: config.AllowPrivate}
	if len(config.Headers) > 0 {
		stored.Headers = make(map[string]string, len(config.Headers))
		for name, value := range config.Headers {
			stored.Headers[name] = value.Reveal()
		}
	}
	plain, _ := json.Marshal(stored) // strings, a map of strings and a bool always encode
	ciphertext, err := s.cipher.Encrypt(string(plain), secret.RowAAD(configTable, configColumn, id))
	if err != nil {
		return "", 0, fmt.Errorf("epg: encrypt guide source config: %w", err)
	}
	return ciphertext, current + 1, nil
}

func (s *Store) Config(ctx context.Context, id string) (livetv.GuideSourceConfig, int64, error) {
	return s.config(ctx, id, false)
}

func (s *Store) EnabledConfig(ctx context.Context, id string) (livetv.GuideSourceConfig, int64, error) {
	return s.config(ctx, id, true)
}

func (s *Store) config(ctx context.Context, id string, requireEnabled bool) (livetv.GuideSourceConfig, int64, error) {
	var (
		enabled    bool
		ciphertext string
		generation int64
	)
	err := s.pool.QueryRow(ctx, `SELECT enabled, config_ciphertext, config_generation FROM tv_epg_sources WHERE id = $1`, id).Scan(&enabled, &ciphertext, &generation)
	if err != nil {
		return livetv.GuideSourceConfig{}, 0, storeError(err)
	}
	if requireEnabled && !enabled {
		return livetv.GuideSourceConfig{}, 0, livetv.ErrNotAvailable
	}
	if ciphertext == "" || s.cipher == nil {
		// Cleared by a restore that had no address for it.
		return livetv.GuideSourceConfig{}, 0, livetv.ErrNotFound
	}
	plain, err := s.cipher.Decrypt(ciphertext, secret.RowAAD(configTable, configColumn, id))
	if err != nil {
		return livetv.GuideSourceConfig{}, 0, fmt.Errorf("epg: decrypt guide source config: %w", err)
	}
	var stored storedConfig
	if err := json.Unmarshal([]byte(plain), &stored); err != nil {
		return livetv.GuideSourceConfig{}, 0, fmt.Errorf("epg: read guide source config: %w", err)
	}
	config := livetv.GuideSourceConfig{Location: livetv.Location{URL: livetv.NewSecret(stored.URL), File: stored.File}, AllowPrivate: stored.AllowPrivate}
	if len(stored.Headers) > 0 {
		config.Headers = make(map[string]livetv.Secret, len(stored.Headers))
		for name, value := range stored.Headers {
			config.Headers[name] = livetv.NewSecret(value)
		}
	}
	return config, generation, nil
}

// replaceLock is the lock a replacement of a source's channel list takes on
// the source's row: exclusive among replacements, so two refreshes of one
// source (on two servers) replace the list in turn, the second deleting
// what the first wrote, rather than both deleting the old list and the
// second failing on the first's rows.
const replaceLock = "FOR NO KEY UPDATE"

// ReplaceGuideChannels records the channels a document listed, in one
// transaction, so a reader sees the old list or the new one.
func (s *Store) ReplaceGuideChannels(ctx context.Context, id string, generation int64, channels []livetv.GuideChannel) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		current, err := getSource(ctx, tx, id, replaceLock)
		if err != nil {
			return err
		}
		if current.ConfigGeneration != generation {
			return livetv.ErrStale
		}
		if _, err := tx.Exec(ctx, `DELETE FROM tv_epg_source_channels WHERE epg_source_id = $1`, id); err != nil {
			return err
		}
		rows := make([][]any, 0, len(channels))
		seen := make(map[string]bool, len(channels))
		for _, c := range channels {
			if c.Key == "" || seen[c.Key] {
				continue
			}
			seen[c.Key] = true
			icon := ""
			if !c.Icon.IsZero() && s.cipher != nil {
				if icon, err = s.cipher.Encrypt(c.Icon.Reveal(), secret.RowAAD(iconTable, iconColumn, id+"/"+c.Key)); err != nil {
					return fmt.Errorf("epg: encrypt guide channel icon: %w", err)
				}
			}
			names := c.DisplayNames
			if names == nil {
				names = []string{}
			}
			declared := c.Declared
			if declared == nil {
				declared = []string{}
			}
			rows = append(rows, []any{id, c.Key, names, icon, c.Declarations, declared})
		}
		if _, err = tx.CopyFrom(ctx, pgx.Identifier{"tv_epg_source_channels"},
			[]string{"epg_source_id", "channel_key", "display_names", "icon_ciphertext", "declarations", "declared"}, pgx.CopyFromRows(rows)); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE tv_epg_sources SET channels_generation = channels_generation + 1,
			channels_config_generation = $2 WHERE id = $1`, id, generation)
		return err
	})
	return storeError(err)
}

// ListGuideChannels answers a page of a source's channels by key, in byte
// order. A search is compared as livetv.NormalizeGuideName compares, which
// the database cannot do the same way for every script, so the rows after
// the cursor are read in order and filtered here until the page is full.
func (s *Store) ListGuideChannels(ctx context.Context, id string, query livetv.GuideChannelQuery) (livetv.GuideChannelPage, error) {
	if _, err := s.GetGuideSource(ctx, id); err != nil {
		return livetv.GuideChannelPage{}, err
	}
	limit := query.Limit
	if limit <= 0 || limit > livetv.MaxGuideChannelPage {
		limit = livetv.MaxGuideChannelPage
	}
	search := livetv.NormalizeGuideName(query.Search)
	sqlLimit := any(limit + 1)
	if search != "" {
		sqlLimit = nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT channel_key, display_names FROM tv_epg_source_channels
		WHERE epg_source_id = $1 AND channel_key COLLATE "C" > $2
		ORDER BY channel_key COLLATE "C" LIMIT $3`, id, query.After, sqlLimit)
	if err != nil {
		return livetv.GuideChannelPage{}, storeError(err)
	}
	defer rows.Close()
	var page livetv.GuideChannelPage
	for rows.Next() {
		var c livetv.GuideChannel
		if err := rows.Scan(&c.Key, &c.DisplayNames); err != nil {
			return livetv.GuideChannelPage{}, storeError(err)
		}
		if search != "" && !strings.Contains(livetv.NormalizeGuideName(c.Key), search) &&
			!slices.ContainsFunc(c.DisplayNames, func(name string) bool { return strings.Contains(livetv.NormalizeGuideName(name), search) }) {
			continue
		}
		if len(page.Channels) == limit {
			page.More = true
			break
		}
		page.Channels = append(page.Channels, c)
	}
	return page, storeError(rows.Err())
}

// liveChannels selects the live channels: every channel of a source that is
// not the built-in scheduled one.
const liveChannels = `source_id <> '` + tv.ScheduledSourceID + `'`

// shownChannels selects the live channels a guide writes rows for: those
// turned on that their source still lists. A channel turned off, or one its
// source no longer lists (absent, whatever its switch says), is in no
// lineup, so its rows would be read by no one; a source of tens of thousands
// of channels, most of them off, costs a refresh only the ones that are on.
// A channel turned on gets its programs from the refresh that asks for
// (TVLiveGuide.ChannelsTurnedOn).
const shownChannels = liveChannels + ` AND enabled AND present`

const mappingColumns = `id, source_id, NOT present AND (last_seen_at IS NULL OR last_seen_at < $1), guide_id, name, enabled,
	COALESCE(guide_source_id, ''), guide_channel_key, guide_match, placeholder_seconds, ` + missesColumns + `,
	COALESCE((SELECT t.epg_source_id FROM tv_channel_guide_misses t WHERE t.channel_id = tv_channels.id AND t.epg_source_id <> tv_channels.guide_source_id), '')`

func (s *Store) scanMappable(row pgx.CollectableRow) (livetv.MappableChannel, error) {
	var (
		c           livetv.MappableChannel
		match       string
		placeholder int
		misses      guideMisses
	)
	err := row.Scan(&c.ID, &c.SourceID, &c.Absent, &c.GuideID, &c.Name, &c.Enabled, &c.Current.GuideSourceID, &c.Current.ChannelKey, &match, &placeholder,
		&misses.count, &misses.since, &misses.last, &c.TakenFrom)
	c.Current.Match, c.Current.Placeholder = livetv.GuideMatch(match), time.Duration(placeholder)*time.Second
	c.LastMiss = livetv.GuideMissesOver(misses.count+1, misses.since, s.now())
	c.GivenUp = livetv.GuideMissesOver(misses.count, misses.since, misses.last)
	c.Kept = misses.count > 0 && (c.Current.Match == livetv.GuideMatchID || c.Current.Match == livetv.GuideMatchName)
	return c, err
}

// GuideSourcesFor lists the enabled guide sources whose next refresh
// could publish programs to some of channelIDs, the live channels turned on
// among them: the one a channel is mapped to, by any rule but off; and for
// a channel no guide maps, every one that has not published its current
// address (never read, its refreshes failed, or the address changed since),
// and, when the channel has a guide id, every one whose last document
// listed that id (as MatchGuide reads it, in any case). A limited guide source
// counts for the channels of its live sources alone.
//
// When a whole source comes on, it may have imported new channels while
// off, when imports ask for no guide refresh. Give every enabled guide that
// serves it a chance to match those channels by name. An individual switch
// needs no such pass, since guides also match channels that are off.
func (s *Store) GuideSourcesFor(ctx context.Context, channelIDs []string, wholeSource bool) ([]string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT source_id, COALESCE(guide_source_id, ''), guide_match = 'none',
			CASE WHEN guide_match = 'none' AND NOT $2 THEN guide_id ELSE '' END
		FROM tv_channels WHERE id = ANY($1) AND `+shownChannels+` AND guide_match NOT IN ('off', 'shared_id')`, channelIDs, wholeSource)
	if err != nil {
		return nil, storeError(err)
	}
	type turned struct {
		Live      string
		Source    string
		Unmatched bool
		GuideID   string
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[turned])
	if err != nil {
		return nil, storeError(err)
	}
	var mapped, unmatched, keys, folded, keyLive []string
	for _, c := range found {
		if c.Source != "" {
			mapped = append(mapped, c.Source)
		}
		if c.Unmatched && !slices.Contains(unmatched, c.Live) {
			unmatched = append(unmatched, c.Live)
		}
		if key := livetv.BoundKey(strings.TrimSpace(c.GuideID)); key != "" {
			keys = append(keys, key)
			folded = append(folded, strings.ToLower(key))
			keyLive = append(keyLive, c.Live)
		}
	}
	if len(mapped) == 0 && len(unmatched) == 0 {
		return nil, nil
	}
	rows, err = s.pool.Query(ctx, `
		SELECT id FROM tv_epg_sources s
		CROSS JOIN LATERAL (SELECT ARRAY(SELECT l.source_id FROM tv_epg_source_scope l WHERE l.epg_source_id = s.id) AS live OFFSET 0) scoped
		CROSS JOIN LATERAL (SELECT
			CASE WHEN s.scope = 'all' THEN $2::text[] ELSE ARRAY(SELECT k.key FROM unnest($2::text[], $6::text[]) k (key, live) WHERE k.live = ANY(scoped.live)) END AS keys,
			CASE WHEN s.scope = 'all' THEN $3::text[] ELSE ARRAY(SELECT k.key FROM unnest($3::text[], $6::text[]) k (key, live) WHERE k.live = ANY(scoped.live)) END AS folded
			OFFSET 0) asked
		WHERE enabled AND (id = ANY($1)
			OR (cardinality($4::text[]) > 0 AND (s.scope = 'all' OR scoped.live && $4)
				AND ($5 OR published_generation = 0 OR published_generation < config_generation))
			OR (cardinality(asked.keys) > 0 AND EXISTS (
				SELECT 1 FROM tv_epg_source_channels c
				WHERE c.epg_source_id = s.id AND (c.channel_key = ANY(asked.keys) OR lower(c.channel_key) = ANY(asked.folded)))))
		ORDER BY id`, mapped, keys, folded, unmatched, wholeSource, keyLive)
	if err != nil {
		return nil, storeError(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	return ids, storeError(err)
}

// ShownChannelsOf lists the live channels that are on of sourceIDs, or of
// every source.
func (s *Store) ShownChannelsOf(ctx context.Context, sourceIDs []string, every bool) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT id FROM tv_channels WHERE `+shownChannels+` AND ($2 OR source_id = ANY($1)) ORDER BY id`, sourceIDs, every)
	if err != nil {
		return nil, storeError(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	return ids, storeError(err)
}

// LiveSourcesOf lists the live sources of channelIDs.
func (s *Store) LiveSourcesOf(ctx context.Context, channelIDs []string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT source_id FROM tv_channels WHERE id = ANY($1) AND `+liveChannels+` ORDER BY source_id`, channelIDs)
	if err != nil {
		return nil, storeError(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	return ids, storeError(err)
}

// SetMappings stores mappings for a caller that did not read the ones it
// replaces: it takes no channel that another guide source holds, and so cannot
// set a mapped channel back to none either, since it cannot tell which source
// asks. It read no scopes either: a limited guide source among those it maps to
// is refused. A refresh uses SetMatched.
func (s *Store) SetMappings(ctx context.Context, mappings map[string]livetv.GuideMapping) error {
	_, err := s.writeMappings(ctx, nil, nil, mappings)
	return err
}

// writeMappings stores the mappings MatchGuide gave from the lineup a refresh
// read (from, by channel id, and the scopes read with it), under the rule that
// keeps one guide source a channel:
//
//   - an administrator's choice (override, off) is never written over;
//   - a channel is written only if it still has the mapping the refresh
//     read: one that another source's refresh mapped while this refresh
//     was reading its document keeps that mapping, and this refresh
//     publishes nothing to it;
//   - with no from (SetMappings), a channel another source holds is not
//     taken;
//   - nothing is written when a guide source it maps to or takes a channel
//     from has another scope than the one read (livetv.ErrStale).
//
// It writes only a channel whose mapping differs, and refers to no guide
// source that is gone. It writes mappingChunk channels a transaction, in id
// order, so that the first refresh of a guide over a lineup of tens of
// thousands of channels holds none of them for long; each channel is
// decided by the rules above whichever transaction writes it. It reports how
// many channels were left as another writer had made them.
func (s *Store) writeMappings(ctx context.Context, from map[string]livetv.GuideMapping, scopes livetv.GuideScopes,
	mappings map[string]livetv.GuideMapping) (lost int, err error) {
	ids := make([]string, 0, len(mappings))
	for id := range mappings {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for chunk := range slices.Chunk(ids, mappingChunk) {
		part := make(map[string]livetv.GuideMapping, len(chunk))
		for _, id := range chunk {
			part[id] = mappings[id]
		}
		left, err := s.writeMappingChunk(ctx, from, scopes, part)
		if err != nil {
			return lost, err
		}
		lost += left
	}
	return lost, nil
}

// mappingChunk is how many channels one transaction of writeMappings writes.
const mappingChunk = 2000

func (s *Store) writeMappingChunk(ctx context.Context, from map[string]livetv.GuideMapping, scopes livetv.GuideScopes,
	mappings map[string]livetv.GuideMapping) (lost int, err error) {
	var ids, sources, keys, matches, fromSources, fromKeys, fromMatches []string
	var checked []bool
	for id, m := range mappings {
		if m.Match == livetv.GuideMatchOverride || m.Match == livetv.GuideMatchOff {
			continue
		}
		if m.Match == "" {
			m.Match = livetv.GuideMatchNone
		}
		was, read := from[id]
		if was.Match == "" {
			was.Match = livetv.GuideMatchNone
		}
		if read && was.GuideSourceID == m.GuideSourceID && was.ChannelKey == m.ChannelKey && was.Match == m.Match {
			// Mapped as the refresh read it: nothing to write, and no row
			// to lock. A refresh of a large lineup locks only the channels
			// whose mapping it changes.
			continue
		}
		ids, sources, keys, matches = append(ids, id), append(sources, m.GuideSourceID), append(keys, m.ChannelKey), append(matches, string(m.Match))
		fromSources, fromKeys, fromMatches = append(fromSources, was.GuideSourceID), append(fromKeys, was.ChannelKey), append(fromMatches, string(was.Match))
		checked = append(checked, read)
	}
	if len(ids) == 0 {
		return 0, nil
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// The guide sources first, as every write takes them: a source
		// deleted meanwhile is found gone here and not referred to. Those a
		// channel is taken from too: whether it may be depends on the scopes
		// of both, which an edit changes under the row's lock.
		live := map[string]bool{}
		rows, err := tx.Query(ctx, `
			SELECT id FROM tv_epg_sources WHERE id = ANY($1) ORDER BY id FOR KEY SHARE`, compact(slices.Concat(sources, fromSources)))
		if err != nil {
			return err
		}
		found, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		for _, id := range found {
			live[id] = true
		}
		// Read once they are locked, so an edit waited for is seen.
		now, err := readScopes(ctx, tx)
		if err != nil {
			return err
		}
		if scopesMoved(scopes, now, found) {
			return livetv.ErrStale
		}
		for i := range sources {
			if sources[i] != "" && !live[sources[i]] {
				sources[i], keys[i], matches[i] = "", "", string(livetv.GuideMatchNone)
			}
		}
		// The channels next, in one order, so two refreshes that map the
		// same channels cannot each hold one the other waits for. The
		// mapping is no key of the row: a viewer's favorite, which takes
		// the channel's key share, does not wait for it.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM tv_channels WHERE id = ANY($1) ORDER BY id FOR NO KEY UPDATE`, ids); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE tv_channels c SET guide_source_id = NULLIF(m.source, ''), guide_channel_key = m.key, guide_match = m.match,
				revision = c.revision + 1, updated_at = now()
			FROM (SELECT * FROM unnest($1::text[], $2::text[], $3::text[], $4::text[], $5::text[], $6::text[], $7::text[], $8::bool[])
				AS m (id, source, key, match, from_source, from_key, from_match, checked) ORDER BY id) m
			WHERE c.id = m.id AND c.`+liveChannels+` AND c.guide_match NOT IN ('override', 'off')
			  AND (COALESCE(c.guide_source_id, ''), c.guide_channel_key, c.guide_match) IS DISTINCT FROM (m.source, m.key, m.match)
			  AND CASE WHEN m.checked
				THEN (COALESCE(c.guide_source_id, ''), c.guide_channel_key, c.guide_match) = (m.from_source, m.from_key, m.from_match)
				ELSE c.guide_source_id IS NULL OR c.guide_source_id = NULLIF(m.source, '') END`,
			ids, sources, keys, matches, fromSources, fromKeys, fromMatches, checked)
		lost = len(ids) - int(tag.RowsAffected())
		return err
	})
	return lost, storeError(err)
}

func compact(values []string) []string {
	out := slices.Clone(values)
	slices.Sort(out)
	out = slices.Compact(out)
	return slices.DeleteFunc(out, func(v string) bool { return v == "" })
}

// SetChannelMapping stores an administrator's mapping for one live channel,
// and answers the channel as an administrator maps it. A scheduled channel is
// refused with a *FieldError: it has no guide mapping.
// In the same transaction the channel loses, from now on, the programs of
// any guide channel it is no longer mapped to; an override's own programs
// come with its source's next refresh.
func (s *Store) SetChannelMapping(ctx context.Context, channelID string, channelRevision int64, mapping livetv.GuideMapping, audit *MappingAudit) (livetv.SourceChannel, error) {
	if err := validateMapping(mapping); err != nil {
		return livetv.SourceChannel{}, err
	}
	var out livetv.SourceChannel
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if audit != nil && audit.Lock != nil {
			if err := audit.Lock(ctx, tx); err != nil {
				return err
			}
		}
		if mapping.Match == livetv.GuideMatchOverride {
			// A guide source that is off is never refreshed: the channel
			// would say it has a guide and show placeholders.
			var enabled bool
			err := tx.QueryRow(ctx, `SELECT enabled FROM tv_epg_sources WHERE id = $1 FOR KEY SHARE`, mapping.GuideSourceID).Scan(&enabled)
			switch {
			case errors.Is(err, pgx.ErrNoRows):
				return &livetv.FieldError{Field: "guide_source_id", Detail: "no such guide source"}
			case err != nil:
				return err
			case !enabled:
				return &livetv.FieldError{Field: "guide_source_id", Detail: "this guide source is turned off"}
			}
		}
		current, err := s.sourceChannel(ctx, tx, channelID, "FOR UPDATE")
		if err != nil {
			return err
		}
		switch {
		case current.SourceID == tv.ScheduledSourceID:
			return &livetv.FieldError{Field: "match", Detail: "a scheduled channel has no guide mapping"}
		case current.Revision != channelRevision:
			return livetv.ErrStale
		}
		if g := current.Guide; mapping.Match == livetv.GuideMatchOverride && (g.Match != livetv.GuideMatchOverride || g.GuideSourceID != mapping.GuideSourceID) {
			// A pick made before the scope left the channel out stays, and
			// its guide channel can still be corrected.
			serves, err := scopeServes(ctx, tx, mapping.GuideSourceID, current.SourceID)
			if err != nil {
				return err
			}
			if !serves {
				return livetv.ScopeRefusesPick()
			}
		}
		placeholder := current.Guide.Placeholder
		if mapping.Placeholder >= 0 {
			placeholder = mapping.Placeholder
		}
		source, key := mapping.GuideSourceID, mapping.ChannelKey
		if mapping.Match != livetv.GuideMatchOverride {
			source, key = "", ""
		}
		if _, err := tx.Exec(ctx, `
			UPDATE tv_channels SET guide_source_id = NULLIF($2, ''), guide_channel_key = $3, guide_match = $4, placeholder_seconds = $5,
				revision = revision + 1, updated_at = now()
			WHERE id = $1`, channelID, source, key, string(mapping.Match), int(placeholder/time.Second)); err != nil {
			return err
		}
		keep := source
		if current.Guide.GuideSourceID != source || current.Guide.ChannelKey != key {
			// Another guide channel: what is there is the old one's, of the
			// same source too, and a refresh that finds the new one missing
			// would keep it.
			keep = ""
		}
		if _, err := clearGuideRows(ctx, tx, channelID, keep, s.now()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM tv_channel_guide_misses WHERE channel_id = $1`, channelID); err != nil {
			return err
		}
		if out, err = s.sourceChannel(ctx, tx, channelID, ""); err != nil {
			return err
		}
		if audit != nil && audit.Record != nil {
			return audit.Record(ctx, tx, current, out)
		}
		return nil
	})
	return out, storeError(err)
}

// MappingAudit records a mapping write in the transaction that makes it:
// Lock runs before any row is read, Record after the write with the channel
// before and after it.
type MappingAudit struct {
	Lock   func(ctx context.Context, tx pgx.Tx) error
	Record func(ctx context.Context, tx pgx.Tx, before, after livetv.SourceChannel) error
}

func validateMapping(m livetv.GuideMapping) error {
	switch m.Match {
	case livetv.GuideMatchOverride:
		switch {
		case m.GuideSourceID == "":
			return &livetv.FieldError{Field: "guide_source_id", Detail: "an override names a guide source"}
		case m.ChannelKey == "" || len(m.ChannelKey) > livetv.MaxKeyBytes || !utf8.ValidString(m.ChannelKey) || strings.ContainsRune(m.ChannelKey, 0):
			return &livetv.FieldError{Field: "channel_key", Detail: "an override names a guide channel's key"}
		}
	case livetv.GuideMatchOff, livetv.GuideMatchNone:
	default:
		return &livetv.FieldError{Field: "match", Detail: "override, off or none"}
	}
	if m.Placeholder > 0 && (m.Placeholder < minPlaceholder || m.Placeholder > maxPlaceholder || m.Placeholder%time.Second != 0) {
		return &livetv.FieldError{Field: "placeholder_seconds", Detail: "0, or from 60 to 86400 seconds"}
	}
	return nil
}

func (s *Store) sourceChannel(ctx context.Context, db querier, id, lock string) (livetv.SourceChannel, error) {
	rows, err := db.Query(ctx, `SELECT `+channelrow.Columns+` FROM tv_channels WHERE id = $1 `+lock, id)
	if err != nil {
		return livetv.SourceChannel{}, err
	}
	return pgx.CollectExactlyOneRow(rows, channelrow.Scan(s.Now()))
}

// validateEdit checks an edit, and puts its scope as it is stored.
func validateEdit(edit *livetv.GuideSourceEdit) error {
	if edit.Scope != nil {
		scope, err := edit.Scope.Checked()
		if err != nil {
			return err
		}
		edit.Scope = &scope
	}
	if edit.Name != nil {
		name := strings.TrimSpace(*edit.Name)
		if name == "" || utf8.RuneCountInString(name) > maxNameRunes || !utf8.ValidString(name) || strings.ContainsRune(name, 0) {
			return &livetv.FieldError{Field: fieldName, Detail: fmt.Sprintf("a name of 1 to %d characters", maxNameRunes)}
		}
	}
	if edit.RefreshInterval != nil {
		if d := *edit.RefreshInterval; d != 0 && (d < minRefreshInterval || d > maxRefreshInterval || d%time.Second != 0) {
			return &livetv.FieldError{Field: "refresh_interval_seconds", Detail: "0, or from 900 to 604800 seconds"}
		}
	}
	if edit.Config == nil {
		return nil
	}
	location := edit.Config.Location
	location.File = strings.TrimSpace(location.File)
	return livetv.ValidateLocation("", location, edit.Config.Headers, edit.Config.AllowPrivate)
}

func storeError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return livetv.ErrNotFound
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23503", "23514", "22021":
			return fmt.Errorf("%w: %s", livetv.ErrInvalid, pgErr.ConstraintName)
		}
	}
	return err
}
