// Package sourcestore keeps live TV sources and their channels on
// PostgreSQL: livetv.SourceStore over tv_sources, tv_channels and
// tv_channel_locators (docs/architecture/tv-live-contract.md).
//
// A source's config (its address, headers and allow_private) is stored
// encrypted, whole, and a channel's stream and logo addresses are stored
// encrypted in a table of their own that backups leave out. None of them is
// ever returned but to the adapter that reads the source, and no error of
// this package carries one.
package sourcestore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/idgen"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// Bounds of a source's own fields.
const (
	maxNameRunes         = 200
	minRefreshInterval   = 900 * time.Second
	maxRefreshInterval   = 604800 * time.Second
	maxStoredStreamLimit = 64
	scheduledSourceID    = "scheduled"
	auditActionCreated   = "created"
	auditActionUpdated   = "updated"
	auditActionDeleted   = "deleted"
	fieldName            = "name"
	fieldStreamLimit     = "stream_limit"
	fieldNumberMode      = "number_mode"
	fieldNumberStart     = "number_start"
	fieldNewChannels     = "new_channels"
	fieldFollowedGroups  = "followed_groups"
	// fieldRemoveUnlistedAfterDays names the removal window in a field error.
	fieldRemoveUnlistedAfterDays = "remove_unlisted_after_days"
	fieldRefreshInterval         = "refresh_interval_seconds"
	fieldTuner                   = "tuner"
	fieldTunerBaseURL            = "tuner.base_url"
	fieldPlaylist                = "playlist"
	uniqueViolation              = "23505"
	tvSourcesDeviceIndex         = "tv_sources_device_idx"
	configTable                  = "tv_sources"
	configColumn                 = "config_ciphertext"
	locatorTable                 = "tv_channel_locators"
	locatorColumn                = "locator_ciphertext"
	logoColumn                   = "logo_ciphertext"
)

// Write is a source write, for the audit hook: the source before and after
// (nil for a create's before and a delete's after). The config is never in
// it; a replaced one shows as a new config generation.
type Write struct {
	Action        string
	Before, After *livetv.Source
}

// AuditFunc records a write inside its transaction and answers what to run
// once the transaction has committed.
type AuditFunc func(ctx context.Context, tx pgx.Tx, w Write) (afterCommit func(), err error)

// Store is livetv.SourceStore on PostgreSQL.
type Store struct {
	db     *pgxpool.Pool
	cipher *secret.Cipher
	now    func() time.Time

	// Audit, when set, records each source write in its transaction.
	Audit AuditFunc
	// ChannelsChanged, when set, is told after a lineup refresh or a switch
	// which channels that are on it changed, turned on or off, or marked
	// absent, and of one whose stream was found unplayable or to play
	// again; SourceChanged, in its place, of a source more than tv.MaxCueIDs
	// of whose channels one write changed, so that viewers get one cue and
	// not hundreds.
	ChannelsChanged func(ctx context.Context, channelIDs []string)
	SourceChanged   func(ctx context.Context, sourceID string)
	// CollectionsChanged, when set, is told after a refresh's removal
	// (Source.RemoveUnlistedAfterDays) of the collections that listed a
	// channel it deleted: their revisions moved.
	CollectionsChanged func(ctx context.Context, collectionIDs []string)
	// TurnedOn, when set, is handed after the commit the channels of a
	// source that is on that following a group turned on
	// (livetv.NewChannels): their guide work is owed, as
	// for a switch. Those a refresh adds or brings back are its caller's,
	// which asks the guides for them (livetv.GuideRequests.RequestServing).
	TurnedOn func(ctx context.Context, sourceID string, channelIDs []string)
}

var _ livetv.SourceStore = (*Store)(nil)

// told tells ChannelsChanged, or SourceChanged for a change to more than
// tv.MaxCueIDs channels, of what a write changed.
func (s *Store) told(ctx context.Context, sourceID string, changed []string) {
	switch {
	case len(changed) == 0:
	case len(changed) > tv.MaxCueIDs && s.SourceChanged != nil:
		s.SourceChanged(ctx, sourceID)
	case s.ChannelsChanged != nil:
		s.ChannelsChanged(ctx, changed)
	}
}

// SetClock sets the clock refreshes read: a measurement that runs days of
// refreshes in seconds moves it. The removal window counts on the
// database's clock (moveRemovalClock), which it does not move.
func (s *Store) SetClock(now func() time.Time) { s.now = now }

func New(db *pgxpool.Pool, cipher *secret.Cipher) *Store {
	return &Store{db: db, cipher: cipher, now: time.Now}
}

// storedConfig is a config as it is encrypted.
type storedConfig struct {
	Tuner    *storedTuner    `json:"tuner,omitempty"`
	Playlist *storedPlaylist `json:"playlist,omitempty"`
}

type storedTuner struct {
	BaseURL string `json:"base_url"`
}

type storedPlaylist struct {
	URL          string            `json:"url,omitempty"`
	File         string            `json:"file,omitempty"`
	Headers      map[string]string `json:"headers,omitempty"`
	AllowPrivate bool              `json:"allow_private,omitempty"`
}

func (s *Store) encryptConfig(id string, config livetv.SourceConfig) (string, error) {
	var stored storedConfig
	if t := config.Tuner; t != nil {
		stored.Tuner = &storedTuner{BaseURL: t.BaseURL.Reveal()}
	}
	if p := config.Playlist; p != nil {
		stored.Playlist = &storedPlaylist{URL: p.Location.URL.Reveal(), File: p.Location.File, AllowPrivate: p.AllowPrivate}
		if len(p.Headers) > 0 {
			stored.Playlist.Headers = make(map[string]string, len(p.Headers))
			for name, value := range p.Headers {
				stored.Playlist.Headers[name] = value.Reveal()
			}
		}
	}
	raw, _ := json.Marshal(stored) // strings, a bool and a map of strings always encode
	out, err := s.cipher.Encrypt(string(raw), secret.RowAAD(configTable, configColumn, id))
	if err != nil {
		return "", errors.New("sourcestore: config cannot be encrypted")
	}
	return out, nil
}

func (s *Store) decryptConfig(id, ciphertext string) (livetv.SourceConfig, error) {
	plain, err := s.cipher.Decrypt(ciphertext, secret.RowAAD(configTable, configColumn, id))
	if err != nil {
		return livetv.SourceConfig{}, errors.New("sourcestore: the stored config cannot be decrypted")
	}
	var stored storedConfig
	if err := json.Unmarshal([]byte(plain), &stored); err != nil {
		return livetv.SourceConfig{}, errors.New("sourcestore: the stored config cannot be read")
	}
	var config livetv.SourceConfig
	if t := stored.Tuner; t != nil {
		config.Tuner = &livetv.TunerConfig{BaseURL: livetv.NewSecret(t.BaseURL)}
	}
	if p := stored.Playlist; p != nil {
		config.Playlist = &livetv.PlaylistConfig{Location: livetv.Location{URL: livetv.NewSecret(p.URL), File: p.File}, AllowPrivate: p.AllowPrivate}
		if len(p.Headers) > 0 {
			config.Playlist.Headers = make(map[string]livetv.Secret, len(p.Headers))
			for name, value := range p.Headers {
				config.Playlist.Headers[name] = livetv.NewSecret(value)
			}
		}
	}
	return config, nil
}

var sourceColumns = `s.id, s.kind, s.name, s.enabled, s.revision, s.created_at, s.updated_at, s.config_ciphertext <> '',
	s.config_generation, s.stream_limit, s.number_mode, s.number_start, s.refresh_interval_seconds, s.device_id, s.status, s.status_code,
	s.last_refresh_at, n.channels, n.present, n.enabled, n.present_enabled, n.mapped, n.unmapped, n.shared, s.held_listed, s.held_absent, s.held_new, s.held_since,
	s.new_channels, s.followed_groups, s.remove_unlisted_after_days, s.changes_heavily, s.infer_program_kinds, n.due,
	s.enabled AND n.channels > n.present AND s.interrupted_refreshes >= ` + strconv.Itoa(livetv.RemovalStalledAfter) + `,
	s.last_success_at, s.failing_since, s.consecutive_failures`

// sourceCounts counts a source's channels in one pass over them, for
// sourceColumns.
var sourceCounts = ` CROSS JOIN LATERAL (SELECT count(*) AS channels, count(*) FILTER (WHERE c.present) AS present,
	count(*) FILTER (WHERE c.enabled) AS enabled, count(*) FILTER (WHERE c.present AND c.enabled) AS present_enabled,
	count(*) FILTER (WHERE c.guide_match IN ('override', 'guide_id', 'name')) AS mapped,
	count(*) FILTER (WHERE c.present AND c.guide_match IN ('none', 'shared_id')) AS unmapped,
	count(*) FILTER (WHERE c.present AND c.guide_match = 'shared_id') AS shared,
	count(*) FILTER (WHERE ` + dueAt("s.remove_unlisted_after_days") + `) AS due
	FROM tv_channels c WHERE c.source_id = s.id) n`

// dueAt is the condition, over c (tv_channels) and s (its source), that a
// channel is due under a window of days (SQL): its count reached the window
// and the source removes it by its second successful refresh from now, as
// one more counted refresh that does not list it is enough.
func dueAt(days string) string {
	return `NOT c.present AND COALESCE(c.absent_clock, 0) <= s.removal_clock - (` + days + `)::bigint * 86400
		AND ((` + days + `) = 0 OR COALESCE(c.absent_from_refresh, 1) <= s.counted_refreshes)`
}

// removalDue counts the channels of source $1 a window of $2 days makes
// due, off the partial index of absent channels; no row for a source that
// is not there or is scheduled.
var removalDue = `SELECT (SELECT count(*) FROM tv_channels c WHERE c.source_id = s.id AND ` + dueAt("$2::int") + `)
	FROM tv_sources s WHERE s.id = $1 AND s.kind <> 'scheduled'`

// RemovalDueAt counts the channels of a source a window of days makes due
// (livetv.SourceAdmin).
func (s *Store) RemovalDueAt(ctx context.Context, id string, days int) (int, error) {
	if days < 0 || days > livetv.MaxRemoveUnlistedAfterDays {
		return 0, fieldError(fieldRemoveUnlistedAfterDays, fmt.Sprintf("must be 0 to %d days", livetv.MaxRemoveUnlistedAfterDays))
	}
	var n int
	err := s.db.QueryRow(ctx, removalDue, id, days).Scan(&n)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, livetv.ErrNotFound
	}
	return n, dbError(err)
}

func scanSource(row pgx.CollectableRow) (livetv.Source, error) {
	var src livetv.Source
	var interval int
	var held livetv.HeldRefresh
	var heldSince *time.Time
	err := row.Scan(&src.ID, &src.Kind, &src.Name, &src.Enabled, &src.Revision, &src.CreatedAt, &src.UpdatedAt, &src.ConfigPresent,
		&src.ConfigGeneration, &src.StreamLimit, &src.NumberMode, &src.NumberStart, &interval, &src.DeviceID, &src.Status, &src.StatusCode,
		&src.LastRefreshAt, &src.ChannelCount, &src.PresentCount, &src.EnabledCount, &src.PresentEnabledCount, &src.MappedCount, &src.UnmappedCount,
		&src.SharedGuideIDCount, &held.Listed, &held.Absent, &held.New, &heldSince,
		&src.NewChannels, &src.FollowedGroups, &src.RemoveUnlistedAfterDays, &src.ChangesHeavily, &src.InferProgramKinds, &src.RemovalDue,
		&src.RemovalStalled, &src.LastSuccessAt, &src.FailingSince, &src.Failures)
	src.RefreshInterval = time.Duration(interval) * time.Second
	if src.Status == livetv.SourceHeld && heldSince != nil {
		held.Since = *heldSince
		src.Held = &held
	}
	return src, err
}

type queryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func getSource(ctx context.Context, db queryer, id string, lock bool) (livetv.Source, error) {
	if lock {
		// The lock is taken by a statement of its own, so that the counts
		// are read by the next one, after any write that held the source
		// meanwhile committed: a statement reads as of when it began, and
		// a count read while waiting would predate that write.
		rows, err := db.Query(ctx, `SELECT 1 FROM tv_sources WHERE id = $1 AND kind <> 'scheduled' FOR UPDATE`, id)
		if err != nil {
			return livetv.Source{}, dbError(err)
		}
		if _, err := pgx.CollectExactlyOneRow(rows, pgx.RowTo[int]); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return livetv.Source{}, livetv.ErrNotFound
			}
			return livetv.Source{}, dbError(err)
		}
	}
	rows, err := db.Query(ctx, `SELECT `+sourceColumns+` FROM tv_sources s`+sourceCounts+` WHERE s.id = $1 AND s.kind <> 'scheduled'`, id)
	if err != nil {
		return livetv.Source{}, dbError(err)
	}
	src, err := pgx.CollectExactlyOneRow(rows, scanSource)
	if errors.Is(err, pgx.ErrNoRows) {
		return livetv.Source{}, livetv.ErrNotFound
	}
	return src, dbError(err)
}

// dbError keeps the contract's errors and wraps the database's, which carry
// no address: no address is ever a query argument but encrypted.
func dbError(err error) error {
	if err == nil || errors.Is(err, livetv.ErrNotFound) || errors.Is(err, livetv.ErrStale) || errors.Is(err, livetv.ErrInvalid) {
		return err
	}
	return fmt.Errorf("sourcestore: %w", err)
}

func (s *Store) ListSources(ctx context.Context) ([]livetv.Source, error) {
	rows, err := s.db.Query(ctx, `SELECT `+sourceColumns+` FROM tv_sources s`+sourceCounts+` WHERE s.kind <> 'scheduled' ORDER BY s.created_at, s.id`)
	if err != nil {
		return nil, dbError(err)
	}
	out, err := pgx.CollectRows(rows, scanSource)
	s.describeAddresses(ctx, out)
	return out, dbError(err)
}

func (s *Store) GetSource(ctx context.Context, id string) (livetv.Source, error) {
	source, err := getSource(ctx, s.db, id, false)
	if err != nil {
		return source, err
	}
	return s.described(ctx, source), nil
}

// described is source with what describeAddresses sets.
func (s *Store) described(ctx context.Context, source livetv.Source) livetv.Source {
	one := []livetv.Source{source}
	s.describeAddresses(ctx, one)
	return one[0]
}

// describeAddresses sets what an administrator may read of each source's
// stored address: AddressOrigin or AddressFile, and MissingFile on a source
// whose file was not found. An address that cannot be read sets none.
func (s *Store) describeAddresses(ctx context.Context, sources []livetv.Source) {
	if len(sources) == 0 {
		return
	}
	at := make(map[string]*livetv.Source, len(sources))
	ids := make([]string, len(sources))
	for i := range sources {
		ids[i] = sources[i].ID
		at[ids[i]] = &sources[i]
	}
	stored, err := s.sealedConfigs(ctx, `SELECT id, config_ciphertext FROM tv_sources WHERE id = ANY($1) AND config_ciphertext <> ''`, ids)
	if err != nil {
		return
	}
	for _, row := range stored {
		config, err := s.decryptConfig(row.ID, row.Ciphertext)
		if err != nil {
			continue // the other sources are still described
		}
		source := at[row.ID]
		switch {
		case config.Tuner != nil:
			source.AddressOrigin = livetv.AddressOrigin(config.Tuner.BaseURL)
		case config.Playlist != nil:
			source.AddressOrigin = livetv.AddressOrigin(config.Playlist.Location.URL)
			source.AddressFile = config.Playlist.Location.File
			if source.Status == livetv.SourceFailed && source.StatusCode == livetv.FailureFileNotFound {
				source.MissingFile = source.AddressFile
			}
		}
	}
}

// SourceAt answers the id of the source read from a web address, or "" when
// none is. A server holds few sources, and each address is sealed, so each
// is opened and compared.
func (s *Store) SourceAt(ctx context.Context, address livetv.Secret) (string, error) {
	stored, err := s.sealedConfigs(ctx, `SELECT id, config_ciphertext FROM tv_sources WHERE config_ciphertext <> '' ORDER BY created_at, id`)
	if err != nil {
		return "", dbError(err)
	}
	for _, row := range stored {
		config, err := s.decryptConfig(row.ID, row.Ciphertext)
		if err != nil {
			continue // one that cannot be opened is not known to be it
		}
		if t := config.Tuner; t != nil && livetv.SameAddress(t.BaseURL, address) {
			return row.ID, nil
		}
		if p := config.Playlist; p != nil && livetv.SameAddress(p.Location.URL, address) {
			return row.ID, nil
		}
	}
	return "", nil
}

// sealedConfig is a source's config as it is stored.
type sealedConfig struct{ ID, Ciphertext string }

func (s *Store) sealedConfigs(ctx context.Context, query string, args ...any) ([]sealedConfig, error) {
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[sealedConfig])
}

// GetPlaybackSource supplies the hub and refresh scheduler without
// counting the source's channels for each join or refresh.
func (s *Store) GetPlaybackSource(ctx context.Context, id string) (livetv.Source, error) {
	var src livetv.Source
	err := s.db.QueryRow(ctx, `
		SELECT id, kind, name, enabled, revision, config_ciphertext <> '', config_generation, stream_limit, status, last_refresh_at
		FROM tv_sources WHERE id = $1 AND kind <> 'scheduled'`, id).
		Scan(&src.ID, &src.Kind, &src.Name, &src.Enabled, &src.Revision, &src.ConfigPresent, &src.ConfigGeneration,
			&src.StreamLimit, &src.Status, &src.LastRefreshAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return livetv.Source{}, livetv.ErrNotFound
	}
	return src, dbError(err)
}

func fieldError(field, detail string) error { return &livetv.FieldError{Field: field, Detail: detail} }

// validate checks an edit of a source of kind. A create must name the
// source and give its config.
func validate(kind tv.SourceKind, edit livetv.SourceEdit, create bool) error {
	if kind != tv.SourceKindTuner && kind != tv.SourceKindPlaylist {
		return fieldError("kind", "must be tuner or playlist")
	}
	if edit.Name != nil || create {
		name := ""
		if edit.Name != nil {
			name = strings.TrimSpace(*edit.Name)
		}
		if name == "" || utf8.RuneCountInString(name) > maxNameRunes {
			return fieldError(fieldName, "must be 1 to 200 characters")
		}
	}
	if edit.Config == nil && create {
		return fieldError(string(kind), "is required")
	}
	if edit.Config != nil {
		if err := ValidateConfig(kind, *edit.Config); err != nil {
			return err
		}
	}
	if edit.StreamLimit != nil {
		switch {
		case kind == tv.SourceKindTuner:
			return fieldError(fieldStreamLimit, "a tuner's limit is its tuner count, read from the device")
		case *edit.StreamLimit < 1 || *edit.StreamLimit > livetv.MaxStreamLimit:
			return fieldError(fieldStreamLimit, fmt.Sprintf("must be 1 to %d", livetv.MaxStreamLimit))
		}
	}
	if m := edit.NumberMode; m != nil && *m != livetv.NumberModeSource && *m != livetv.NumberModeIgnore && *m != livetv.NumberModeListOrder {
		return fieldError(fieldNumberMode, "must be source, ignore or list_order")
	}
	if n := edit.NumberStart; n != nil && (*n < livetv.MinNumberStart || *n > livetv.MaxNumberStart) {
		return fieldError(fieldNumberStart, fmt.Sprintf("must be %d to %d", livetv.MinNumberStart, livetv.MaxNumberStart))
	}
	if d := edit.RefreshInterval; d != nil && *d != 0 && (*d < minRefreshInterval || *d > maxRefreshInterval || *d%time.Second != 0) {
		return fieldError(fieldRefreshInterval, "must be 0, or 900 to 604800 seconds")
	}
	if m := edit.NewChannels; m != nil && *m != livetv.NewChannelsOff && *m != livetv.NewChannelsOn && *m != livetv.NewChannelsGroups {
		return fieldError(fieldNewChannels, "must be off, on or groups")
	}
	if d := edit.RemoveUnlistedAfterDays; d != nil && (*d < 0 || *d > livetv.MaxRemoveUnlistedAfterDays) {
		return fieldError(fieldRemoveUnlistedAfterDays, fmt.Sprintf("must be 0 to %d days", livetv.MaxRemoveUnlistedAfterDays))
	}
	if groups := edit.FollowedGroups; groups != nil {
		return livetv.FollowedGroupsError(*groups)
	}
	return nil
}

// followedGroups is a list of followed groups as stored.
func followedGroups(groups []string) []string { return livetv.NormalizeFollowedGroups(groups) }

// newlyFollowed is the groups whose channels an edit from before to after
// turns on: the groups after follows that before did not. A source that
// does not follow groups follows none.
func newlyFollowed(before, after livetv.Source) []string {
	if after.NewChannels != livetv.NewChannelsGroups {
		return nil
	}
	var had []string
	if before.NewChannels == livetv.NewChannelsGroups {
		had = before.FollowedGroups
	}
	var out []string
	for _, g := range after.FollowedGroups {
		if !slices.Contains(had, g) {
			out = append(out, g)
		}
	}
	return out
}

// ValidateConfig checks a config for a source of kind, as a create or an
// edit does: the kind's member and no other, an address the server may
// fetch, a file path, headers that can be sent. A refusal names the member
// and never its value.
func ValidateConfig(kind tv.SourceKind, config livetv.SourceConfig) error {
	switch kind {
	case tv.SourceKindTuner:
		if config.Tuner == nil || config.Playlist != nil {
			return fieldError(fieldTuner, "a tuner source takes a tuner")
		}
		return livetv.ValidateAddress(fieldTunerBaseURL, config.Tuner.BaseURL, livetv.AddressPolicy{AllowPrivate: true})
	case tv.SourceKindPlaylist:
		p := config.Playlist
		if p == nil || config.Tuner != nil {
			return fieldError(fieldPlaylist, "a playlist source takes a playlist")
		}
		return livetv.ValidateLocation(fieldPlaylist+".", p.Location, p.Headers, p.AllowPrivate)
	}
	return fieldError("kind", "must be tuner or playlist")
}

// inTx runs fn in a transaction and, after it commits, what fn handed back.
func (s *Store) inTx(ctx context.Context, fn func(tx pgx.Tx) (func(), error)) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return dbError(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	after, err := fn(tx)
	if err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return dbError(err)
	}
	if after != nil {
		after()
	}
	return nil
}

func (s *Store) audit(ctx context.Context, tx pgx.Tx, w Write) (func(), error) {
	if s.Audit == nil {
		return nil, nil
	}
	return s.Audit(ctx, tx, w)
}

func (s *Store) CreateSource(ctx context.Context, kind tv.SourceKind, edit livetv.SourceEdit) (livetv.Source, error) {
	if err := validate(kind, edit, true); err != nil {
		return livetv.Source{}, err
	}
	id, err := idgen.NextID()
	if err != nil {
		return livetv.Source{}, dbError(err)
	}
	ciphertext, err := s.encryptConfig(id, *edit.Config)
	if err != nil {
		return livetv.Source{}, err
	}
	enabled := edit.Enabled != nil && *edit.Enabled
	limit := livetv.DefaultStreamLimit
	if edit.StreamLimit != nil {
		limit = *edit.StreamLimit
	}
	mode := livetv.NumberModeSource
	if edit.NumberMode != nil {
		mode = *edit.NumberMode
	}
	start := livetv.MinNumberStart
	if edit.NumberStart != nil {
		start = *edit.NumberStart
	}
	interval := livetv.DefaultRefreshInterval
	if edit.RefreshInterval != nil {
		interval = *edit.RefreshInterval
	}
	newChannels, followed := livetv.NewChannelsOff, []string{}
	if edit.NewChannels != nil {
		newChannels = *edit.NewChannels
	}
	if edit.FollowedGroups != nil {
		followed = followedGroups(*edit.FollowedGroups)
	}
	removeAfter, heavy := livetv.DefaultRemoveUnlistedAfterDays, false
	if edit.RemoveUnlistedAfterDays != nil {
		removeAfter = *edit.RemoveUnlistedAfterDays
	}
	if edit.ChangesHeavily != nil {
		heavy = *edit.ChangesHeavily
	}
	infer := edit.InferProgramKinds == nil || *edit.InferProgramKinds
	var created livetv.Source
	err = s.inTx(ctx, func(tx pgx.Tx) (func(), error) {
		// One count at a time, so two creates cannot both be the
		// twentieth.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('tv_sources.live'))`); err != nil {
			return nil, dbError(err)
		}
		var count int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM tv_sources WHERE kind <> 'scheduled'`).Scan(&count); err != nil {
			return nil, dbError(err)
		}
		if count >= livetv.MaxSources {
			return nil, livetv.ErrLimitReached
		}
		now := s.now()
		// A tuner added by the id discovery found holds that id from now:
		// a second create for the device is refused before either refreshes.
		device := ""
		if t := edit.Config.Tuner; t != nil && kind == tv.SourceKindTuner {
			device = strings.TrimSpace(t.DeviceID)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO tv_sources (id, kind, name, enabled, config_ciphertext, config_generation, stream_limit, number_mode,
				number_start, refresh_interval_seconds, device_id, new_channels, followed_groups, remove_unlisted_after_days,
				changes_heavily, infer_program_kinds, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, 1, $6, $7, $11, $8, $10, $12, $13, $14, $15, $16, $9, $9)`,
			id, kind, strings.TrimSpace(*edit.Name), enabled, ciphertext, limit, mode, int(interval/time.Second), now, device, start,
			newChannels, followed, removeAfter, heavy, infer); err != nil {
			if isUniqueViolation(err, tvSourcesDeviceIndex) {
				return nil, livetv.ErrDeviceInUse
			}
			return nil, dbError(err)
		}
		src, err := getSource(ctx, tx, id, false)
		if err != nil {
			return nil, err
		}
		created = src
		return s.audit(ctx, tx, Write{Action: auditActionCreated, After: &src})
	})
	if err != nil {
		return created, err
	}
	return s.described(ctx, created), nil
}

func (s *Store) UpdateSource(ctx context.Context, id string, revision int64, edit livetv.SourceEdit) (livetv.Source, error) {
	var (
		before, updated livetv.Source
		renumbered      []string
		followedOn      []string
		// listedOn are those of followedOn the source lists: an absent
		// channel turned on is in no lineup and needs no guide work.
		listedOn []string
	)
	err := s.inTx(ctx, func(tx pgx.Tx) (func(), error) {
		var err error
		if before, err = getSource(ctx, tx, id, true); err != nil {
			return nil, err
		}
		if before.Revision != revision {
			return nil, livetv.ErrStale
		}
		if err := validate(before.Kind, edit, false); err != nil {
			return nil, err
		}
		after := before
		if edit.Name != nil {
			after.Name = strings.TrimSpace(*edit.Name)
		}
		if edit.Enabled != nil {
			after.Enabled = *edit.Enabled
		}
		if edit.StreamLimit != nil {
			after.StreamLimit = *edit.StreamLimit
		}
		if edit.NumberMode != nil {
			after.NumberMode = *edit.NumberMode
		}
		if edit.NumberStart != nil {
			after.NumberStart = *edit.NumberStart
		}
		if edit.RefreshInterval != nil {
			after.RefreshInterval = *edit.RefreshInterval
		}
		if edit.NewChannels != nil {
			after.NewChannels = *edit.NewChannels
		}
		if edit.FollowedGroups != nil {
			after.FollowedGroups = followedGroups(*edit.FollowedGroups)
		}
		if edit.RemoveUnlistedAfterDays != nil {
			after.RemoveUnlistedAfterDays = *edit.RemoveUnlistedAfterDays
		}
		if edit.ChangesHeavily != nil {
			after.ChangesHeavily = *edit.ChangesHeavily
		}
		if edit.InferProgramKinds != nil {
			after.InferProgramKinds = *edit.InferProgramKinds
		}
		ciphertext, generation, device := "", before.ConfigGeneration, before.DeviceID
		if edit.Config != nil {
			if ciphertext, err = s.encryptConfig(id, *edit.Config); err != nil {
				return nil, err
			}
			// A new address may be another device: one named by the id
			// discovery found holds that id now, as a create does; one
			// named by address is identified at the next refresh.
			generation, device = generation+1, ""
			if t := edit.Config.Tuner; t != nil {
				device = strings.TrimSpace(t.DeviceID)
			}
		}
		// Turning the source off, giving it another address, or changing
		// how its removal is counted (its refresh interval, window, or
		// whether it changes heavily) stops its removal clock: the next
		// successful refresh starts it again, and time before the edit is
		// never counted under it.
		if _, err := tx.Exec(ctx, `
			UPDATE tv_sources SET name = $2, enabled = $3, stream_limit = $4, number_mode = $5, refresh_interval_seconds = $6,
				config_ciphertext = CASE WHEN $7 = '' THEN config_ciphertext ELSE $7 END, config_generation = $8, device_id = $9,
				number_start = $11, new_channels = $12, followed_groups = $13, remove_unlisted_after_days = $14, changes_heavily = $15,
				infer_program_kinds = $16,
				status = CASE WHEN config_generation = $8 THEN status ELSE 'never_refreshed' END,
				status_code = CASE WHEN config_generation = $8 THEN status_code ELSE '' END,
				last_refresh_at = CASE WHEN config_generation = $8 THEN last_refresh_at END,
				failing_since = CASE WHEN config_generation = $8 THEN failing_since END,
				consecutive_failures = CASE WHEN config_generation = $8 THEN consecutive_failures ELSE 0 END,
				held_since = CASE WHEN config_generation = $8 THEN held_since END,
				held_listed = CASE WHEN config_generation = $8 THEN held_listed ELSE 0 END,
				held_absent = CASE WHEN config_generation = $8 THEN held_absent ELSE 0 END,
				held_new = CASE WHEN config_generation = $8 THEN held_new ELSE 0 END,
				interrupted_refreshes = CASE WHEN config_generation = $8 THEN interrupted_refreshes ELSE 0 END,
				removal_clock_at = CASE WHEN $3 AND config_generation = $8 AND refresh_interval_seconds = $6
					AND remove_unlisted_after_days = $14 AND changes_heavily = $15 THEN removal_clock_at END,
				revision = revision + 1, updated_at = $10
			WHERE id = $1`,
			id, after.Name, after.Enabled, after.StreamLimit, after.NumberMode, int(after.RefreshInterval/time.Second),
			ciphertext, generation, device, s.now(), after.NumberStart, after.NewChannels, after.FollowedGroups,
			after.RemoveUnlistedAfterDays, after.ChangesHeavily, after.InferProgramKinds); err != nil {
			if isUniqueViolation(err, tvSourcesDeviceIndex) {
				return nil, livetv.ErrDeviceInUse
			}
			return nil, dbError(err)
		}
		// Turning list order on, or moving its start, numbers the channels
		// again at once; turning it off hands them back at the next
		// refresh, as any change of mode does.
		if after.NumberMode == livetv.NumberModeListOrder && (before.NumberMode != after.NumberMode || before.NumberStart != after.NumberStart) {
			if renumbered, err = s.renumberInListOrder(ctx, tx, id, after.NumberStart); err != nil {
				return nil, err
			}
		}
		// Following a group turns on, once, the channels it has, present or
		// absent: an absent one comes back on.
		if groups := newlyFollowed(before, after); len(groups) > 0 {
			if followedOn, listedOn, err = s.turnOnGroups(ctx, tx, id, groups); err != nil {
				return nil, err
			}
		}
		if updated, err = getSource(ctx, tx, id, false); err != nil {
			return nil, err
		}
		return s.audit(ctx, tx, Write{Action: auditActionUpdated, Before: &before, After: &updated})
	})
	// Viewers see a renumber of a source that was on and stays on: one that
	// is off is in no lineup, and one turned on or off by the same edit is
	// told whole by its caller.
	if err == nil && before.Enabled && updated.Enabled {
		s.told(ctx, id, append(renumbered, listedOn...))
	}
	updated.TurnedOn = len(followedOn)
	if err == nil && updated.Enabled && len(listedOn) > 0 && s.TurnedOn != nil {
		// A source that is off is in no lineup: its channels get their
		// guide work when it is turned on.
		s.TurnedOn(ctx, id, listedOn)
	}
	if err != nil {
		return updated, err
	}
	return s.described(ctx, updated), nil
}

// turnOnGroups turns on the channels of a source in groups that are off,
// lineupChunk a statement, and answers which, and which of those the source
// lists (present): an absent one is in no lineup.
func (s *Store) turnOnGroups(ctx context.Context, tx pgx.Tx, sourceID string, groups []string) (ids, present []string, err error) {
	for {
		rows, err := tx.Query(ctx, `
			UPDATE tv_channels SET enabled = true, revision = revision + 1, updated_at = $3
			WHERE id IN (SELECT id FROM tv_channels WHERE source_id = $1 AND NOT enabled AND source_group COLLATE "C" = ANY($2)
				ORDER BY id LIMIT $4 FOR NO KEY UPDATE)
			RETURNING id, present`, sourceID, groups, s.now(), lineupChunk)
		if err != nil {
			return nil, nil, dbError(err)
		}
		type turned struct {
			id     string
			listed bool
		}
		chunk, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (turned, error) {
			var t turned
			return t, row.Scan(&t.id, &t.listed)
		})
		if err != nil {
			return nil, nil, dbError(err)
		}
		for _, t := range chunk {
			ids = append(ids, t.id)
			if t.listed {
				present = append(present, t.id)
			}
		}
		if len(chunk) < lineupChunk {
			return ids, present, nil
		}
	}
}

// DeleteSourceChannels deletes a source with its channels, and answers their
// ids, as it locked them in its transaction: viewers are told of exactly those.
func (s *Store) DeleteSourceChannels(ctx context.Context, id string, revision int64) ([]string, error) {
	var removed []string
	err := s.inTx(ctx, func(tx pgx.Tx) (func(), error) {
		before, err := getSource(ctx, tx, id, true)
		if err != nil {
			return nil, err
		}
		if before.Revision != revision {
			return nil, livetv.ErrStale
		}
		// A guide source limited to it is limited to one less: its body
		// changes, and so must its validator. A guide source is locked before
		// any channel, as a guide's own writes lock them.
		if _, err := tx.Exec(ctx, `
			UPDATE tv_epg_sources SET revision = revision + 1, updated_at = now()
			WHERE id IN (SELECT g.id FROM tv_epg_sources g WHERE g.id IN (SELECT epg_source_id FROM tv_epg_source_scope WHERE source_id = $1)
				ORDER BY g.id FOR UPDATE)`, id); err != nil {
			return nil, dbError(err)
		}
		// Every collection that lists one of the source's channels gets a
		// new revision, since its channel list is about to change: the
		// channels, then the collections in id order, as a channel's own
		// delete takes them (tv.Repository.DeleteChannel), so the two
		// cannot deadlock.
		rows, err := tx.Query(ctx, `SELECT id FROM tv_channels WHERE source_id = $1 ORDER BY id FOR UPDATE`, id)
		if err != nil {
			return nil, dbError(err)
		}
		if removed, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return nil, dbError(err)
		}
		if _, err := tx.Exec(ctx, `
			WITH listing AS (
				SELECT c.id FROM tv_collections c
				WHERE c.id IN (SELECT cc.collection_id FROM tv_collection_channels cc
				               JOIN tv_channels ch ON ch.id = cc.channel_id WHERE ch.source_id = $1
				               UNION ALL SELECT x.collection_id FROM tv_collection_left_out x
				               JOIN tv_channels ch ON ch.id = x.channel_id WHERE ch.source_id = $1)
				ORDER BY c.id FOR UPDATE OF c
			)
			UPDATE tv_collections SET revision = revision + 1, updated_at = now()
			WHERE id IN (SELECT id FROM listing)`, id); err != nil {
			return nil, dbError(err)
		}
		// Uploaded logos go to the collector, as a removal's do.
		if err := queueUploadedLogos(ctx, tx, removed); err != nil {
			return nil, err
		}
		// The channels go by cascade, and with them their addresses,
		// programs, favorites and places in collections.
		if _, err := tx.Exec(ctx, `DELETE FROM tv_sources WHERE id = $1 AND kind <> 'scheduled'`, id); err != nil {
			return nil, dbError(err)
		}
		return s.audit(ctx, tx, Write{Action: auditActionDeleted, Before: &before})
	})
	if err != nil {
		return nil, err
	}
	return removed, nil
}

func (s *Store) Config(ctx context.Context, id string) (livetv.SourceConfig, int64, error) {
	return s.config(ctx, id, false)
}

func (s *Store) EnabledConfig(ctx context.Context, id string) (livetv.SourceConfig, int64, error) {
	return s.config(ctx, id, true)
}

func (s *Store) config(ctx context.Context, id string, requireEnabled bool) (livetv.SourceConfig, int64, error) {
	var ciphertext string
	var generation int64
	var enabled bool
	err := s.db.QueryRow(ctx, `SELECT enabled, config_ciphertext, config_generation FROM tv_sources WHERE id = $1 AND kind <> 'scheduled'`, id).
		Scan(&enabled, &ciphertext, &generation)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return livetv.SourceConfig{}, 0, livetv.ErrNotFound
	case err != nil:
		return livetv.SourceConfig{}, 0, dbError(err)
	case requireEnabled && !enabled:
		return livetv.SourceConfig{}, 0, livetv.ErrNotAvailable
	case ciphertext == "":
		// Restored without its address: there is nothing to read.
		return livetv.SourceConfig{}, 0, livetv.ErrNotFound
	}
	config, err := s.decryptConfig(id, ciphertext)
	return config, generation, err
}

// failedAgain counts one more failure in a row at $3, or starts a row of
// them. A row that began before anyone counted begins with the last refresh
// known to have failed.
const failedAgain = `consecutive_failures = CASE WHEN status = 'failed' THEN consecutive_failures + 1 ELSE 1 END,
			failing_since = CASE WHEN status = 'failed' THEN COALESCE(failing_since, last_refresh_at, $3) ELSE $3 END`

func isUniqueViolation(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == uniqueViolation && pgErr.ConstraintName == constraint
}

// RecordFailureAt records a refresh failure of the config generation the
// refresh read, and nothing when the source has moved on to another one
// meanwhile: that config's own refresh will say how it went.
func (s *Store) RecordFailureAt(ctx context.Context, sourceID string, generation int64, code string) error {
	tag, err := s.db.Exec(ctx, `UPDATE tv_sources SET status = 'failed', status_code = $2, last_refresh_at = $3, removal_clock_at = NULL,
			interrupted_refreshes = interrupted_refreshes + 1, `+failedAgain+`
		WHERE id = $1 AND kind <> 'scheduled' AND config_generation = $4`, sourceID, code, s.now(), generation)
	if err != nil {
		return dbError(err)
	}
	if tag.RowsAffected() == 0 {
		return s.sourceExists(ctx, sourceID)
	}
	return nil
}

// RecordForcedRefresh records in the audit log an administrator's refresh
// of the source applied past the shrink gate (livetv.ShouldHoldLineup),
// with the source's status as it was: one row a request. The force itself
// is the refresh's own (ApplyLineupReturning), never stored.
func (s *Store) RecordForcedRefresh(ctx context.Context, sourceID string) error {
	var audit *auditmutation.Entry
	err := s.inTx(ctx, func(tx pgx.Tx) (func(), error) {
		// The acting accounts first, as every audited write locks them.
		if err := auditmutation.LockActors(ctx, tx); err != nil {
			return nil, err
		}
		var status livetv.SourceStatus
		err := tx.QueryRow(ctx, `SELECT status FROM tv_sources WHERE id = $1 AND kind <> 'scheduled'`, sourceID).Scan(&status)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return nil, livetv.ErrNotFound
		case err != nil:
			return nil, dbError(err)
		}
		audit, err = auditmutation.RecordMutation(ctx, tx, auditmutation.ActionTVSourceRefreshForced, auditmutation.TargetTVSource, sourceID,
			http.StatusAccepted, auditmutation.Changes(nil, map[string]any{"force": true, "status": string(status)}))
		return func() {
			if audit != nil {
				auditmutation.CommitMutation(ctx, audit)
			}
		}, err
	})
	return err
}
