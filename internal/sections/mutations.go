package sections

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/idgen"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var (
	ErrInvalidSectionConfig    = errors.New("invalid section config")
	ErrSectionRevisionMismatch = errors.New("section revision mismatch")
	// ErrReferencesChanged is returned by WriteSectionInTx when the
	// section's collection references changed between its first read and
	// the row lock. Taking the new collection parents under the section
	// lock would reverse Repository.attemptMutation's order, so the caller
	// rolls the transaction back and starts again from the read.
	ErrReferencesChanged    = errors.New("the section's collection references changed while it was written")
	ErrSectionOrderMismatch = errors.New("ordered IDs must name each section in the surface exactly once")
)

type sectionTransactionKey struct{}

func sectionTransaction(ctx context.Context) pgx.Tx {
	tx, ok := ctx.Value(sectionTransactionKey{}).(pgx.Tx)
	if !ok {
		panic("section write requires a transaction")
	}
	return tx
}

type sectionDB interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

func (r *Repository) query(ctx context.Context) sectionDB {
	if tx, ok := ctx.Value(sectionTransactionKey{}).(pgx.Tx); ok {
		return tx
	}
	return r.pool
}

type sectionSurface struct {
	scope   string
	library int
}

func surfaceOf(scope string, library *int) sectionSurface {
	out := sectionSurface{scope: scope}
	if library != nil {
		out.library = *library
	}
	return out
}
func (s sectionSurface) libraryArg() any {
	if s.library == 0 {
		return nil
	}
	return s.library
}

type sectionMutation struct {
	freshIncoming bool
	where         string
	args          []any
	incoming      []*PageSection
	surfaces      []sectionSurface
	rowID         string
	expected      *int64
	scopeWitness  *sectionSurface
}

func rowMutation(id string) sectionMutation {
	return sectionMutation{where: "id=$1", args: []any{id}, rowID: id}
}
func scopeMutation(scope string, library *int) sectionMutation {
	s := surfaceOf(scope, library)
	return sectionMutation{where: "scope=$1 AND library_id IS NOT DISTINCT FROM $2", args: []any{scope, s.libraryArg()}, surfaces: []sectionSurface{s}, scopeWitness: &s}
}
func referencesOf(sections []*PageSection) []string {
	ids := []string{}
	for _, section := range sections {
		ids = append(ids, LibraryCollectionIDsOf(section.Config)...)
	}
	return ids
}

func (r *Repository) SectionRevision(ctx context.Context, id string) (int64, error) {
	return sectionRevision(ctx, r.query(ctx), id)
}
func sectionRevision(ctx context.Context, q sectionDB, id string) (int64, error) {
	var revision int64
	err := q.QueryRow(ctx, `SELECT v.revision FROM page_sections s JOIN page_section_revisions v ON v.section_id=s.id WHERE s.id=$1`, id).Scan(&revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrSectionNotFound
	}
	return revision, err
}
func (r *Repository) ScopeRevision(ctx context.Context, scope string, library *int) (int64, error) {
	return scopeRevision(ctx, r.query(ctx), surfaceOf(scope, library))
}
func scopeRevision(ctx context.Context, q sectionDB, s sectionSurface) (int64, error) {
	var revision int64
	err := q.QueryRow(ctx, `SELECT COALESCE((SELECT revision FROM page_section_scope_revisions WHERE scope=$1 AND library_id=$2),1)`, s.scope, s.library).Scan(&revision)
	return revision, err
}
func (m sectionMutation) revision(ctx context.Context, q sectionDB) (int64, error) {
	if m.scopeWitness != nil {
		return scopeRevision(ctx, q, *m.scopeWitness)
	}
	return sectionRevision(ctx, q, m.rowID)
}

// Every runtime section writer uses this database-only transaction. Locks are
// acquired in one order: collection parents, sorted section targets, then sorted
// surface counters. Parent witness writes cooperate with collection deletion;
// narrow revision triggers update section validators after these locks are held.
func (r *Repository) mutate(ctx context.Context, m sectionMutation, write func(context.Context) error) error {
	if _, ok := ctx.Value(sectionTransactionKey{}).(pgx.Tx); ok {
		return write(ctx)
	}
	for attempt := range 4 {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := r.attemptMutation(ctx, m, write)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		pgerr, ok := errors.AsType[*pgconn.PgError](err)
		if !ok || pgerr.Code != "40001" {
			return err
		}
		if m.expected != nil && *m.expected != -1 {
			current, readErr := m.revision(ctx, r.pool)
			if readErr != nil {
				return readErr
			}
			if current != *m.expected {
				return fmt.Errorf("%w: %w", ErrSectionRevisionMismatch, err)
			}
		}
		if attempt == 3 {
			return err
		}
	}
	panic("unreachable section retry")
}
func (r *Repository) attemptMutation(ctx context.Context, m sectionMutation, write func(context.Context) error) error {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if m.expected != nil {
		revision, err := m.revision(ctx, tx)
		if err != nil {
			return err
		}
		if *m.expected != -1 && revision != *m.expected {
			return ErrSectionRevisionMismatch
		}
	}
	var previous []*PageSection
	if m.where != "" {
		rows, err := tx.Query(ctx, "SELECT "+sectionColumns+" FROM page_sections WHERE "+m.where+" ORDER BY id", m.args...)
		if err != nil {
			return err
		}
		previous, err = scanSections(rows)
		rows.Close()
		if err != nil {
			return err
		}
	}
	// Only newly introduced references require existence. Existing broken
	// references can still be reordered, repaired, or removed.
	oldByID := make(map[string][]string, len(previous))
	for _, row := range previous {
		oldByID[row.ID] = referencesOf([]*PageSection{row})
	}
	var incoming []string
	for _, row := range m.incoming {
		if len(row.Config) > 0 {
			var config struct {
				Reference string `json:"library_collection_id"`
			}
			if err := json.Unmarshal(row.Config, &config); err != nil {
				return fmt.Errorf("%w: collection reference must be a string in a JSON object", ErrInvalidSectionConfig)
			}
		}
		for _, id := range referencesOf([]*PageSection{row}) {
			if m.freshIncoming || !slices.Contains(oldByID[row.ID], id) {
				incoming = append(incoming, id)
			}
		}
	}
	if err := catalog.LockLibraryCollectionReferences(ctx, tx, referencesOf(previous), incoming); err != nil {
		return err
	}
	ids := make([]string, 0, len(previous))
	surfaces := slices.Clone(m.surfaces)
	for _, section := range previous {
		ids = append(ids, section.ID)
		surfaces = append(surfaces, surfaceOf(section.Scope, section.LibraryID))
	}
	for _, section := range m.incoming {
		surfaces = append(surfaces, surfaceOf(section.Scope, section.LibraryID))
	}
	heroes, err := featuredRowsBeside(ctx, tx, m.incoming)
	if err != nil {
		return err
	}
	ids = append(ids, heroes...)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if len(ids) > 0 {
		rows, err := tx.Query(ctx, `SELECT id FROM page_sections WHERE id=ANY($1) ORDER BY id FOR UPDATE`, ids)
		if err != nil {
			return err
		}
		for rows.Next() {
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}
	if err := lockSurfaces(ctx, tx, surfaces); err != nil {
		return err
	}
	if err := write(context.WithValue(ctx, sectionTransactionKey{}, tx)); err != nil {
		return err
	}
	// A guarded no-op still consumes its original witness. Triggers advance real
	// writes; this reservation covers empty restores/orders and no-op branches.
	if m.expected != nil {
		if m.scopeWitness != nil {
			s := *m.scopeWitness
			if _, err := tx.Exec(ctx, `UPDATE page_section_scope_revisions SET revision=revision+1 WHERE scope=$1 AND library_id=$2`, s.scope, s.library); err != nil {
				return err
			}
		} else {
			if _, err := tx.Exec(ctx, `UPDATE page_section_revisions SET revision=revision+1 WHERE section_id=$1`, m.rowID); err != nil {
				return err
			}
		}
	}
	return tx.Commit(ctx)
}
func (r *Repository) Create(ctx context.Context, s *PageSection) (out *PageSection, err error) {
	featured, webOnly := s.Featured, s.WebOnly
	err = r.mutate(ctx, sectionMutation{incoming: []*PageSection{s}}, func(ctx context.Context) error {
		s.Featured, s.WebOnly = featured, webOnly
		var e error
		out, e = r.create(ctx, s)
		if e != nil {
			return e
		}
		return r.keepSingleFeatured(ctx, out)
	})
	return
}
func (r *Repository) Update(ctx context.Context, s *PageSection) error {
	m := rowMutation(s.ID)
	m.incoming = []*PageSection{s}
	featured, webOnly := s.Featured, s.WebOnly
	return r.mutate(ctx, m, func(ctx context.Context) error {
		s.Featured, s.WebOnly = featured, webOnly
		return r.updateHero(ctx, s)
	})
}
func (r *Repository) UpdateIfRevision(ctx context.Context, s *PageSection, expected int64) error {
	m := rowMutation(s.ID)
	m.incoming = []*PageSection{s}
	m.expected = &expected
	featured, webOnly := s.Featured, s.WebOnly
	return r.mutate(ctx, m, func(ctx context.Context) error {
		s.Featured, s.WebOnly = featured, webOnly
		return r.updateHero(ctx, s)
	})
}

// updateHero updates s and, when the update makes s featured, unfeatures
// the rest of its surface. Editing a row that already was the hero leaves
// the other rows alone, so a rename or a library rename never moves it.
func (r *Repository) updateHero(ctx context.Context, s *PageSection) error {
	var wasFeatured bool
	if s.Featured {
		err := r.query(ctx).QueryRow(ctx, `SELECT featured FROM page_sections WHERE id = $1`, s.ID).Scan(&wasFeatured)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("reading section hero flag: %w", err)
		}
	}
	if err := r.update(ctx, s); err != nil {
		return err
	}
	if wasFeatured {
		return nil
	}
	return r.keepSingleFeatured(ctx, s)
}

// featuredRowsBeside lists the featured rows on the surface of each
// featured incoming section: the rows a hero write may unfeature. They are
// locked with the written rows, by id, without their collection parents,
// since unfeaturing a row leaves its references alone.
func featuredRowsBeside(ctx context.Context, tx pgx.Tx, incoming []*PageSection) ([]string, error) {
	var ids []string
	seen := map[sectionSurface]bool{}
	for _, s := range incoming {
		surface := surfaceOf(s.Scope, s.LibraryID)
		if !s.Featured || seen[surface] {
			continue
		}
		seen[surface] = true
		rows, err := tx.Query(ctx, `SELECT id FROM page_sections WHERE scope = $1 AND library_id IS NOT DISTINCT FROM $2 AND featured`,
			surface.scope, surface.libraryArg())
		if err != nil {
			return nil, err
		}
		featured, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return nil, err
		}
		ids = append(ids, featured...)
	}
	return ids, nil
}

// keepSingleFeatured keeps a written featured row the surface's one hero. An
// enabled row clears every other featured row. A disabled featured row yields
// to an enabled hero when one exists; otherwise it replaces the other disabled
// hero settings, so the admin editor still shows at most one hero badge.
func (r *Repository) keepSingleFeatured(ctx context.Context, s *PageSection) error {
	if !s.Featured {
		return nil
	}
	if s.Enabled {
		return r.clearFeaturedForSurface(ctx, s.Scope, s.LibraryID, s.ID)
	}
	enabledOther, err := r.hasEnabledFeaturedOther(ctx, s)
	if err != nil {
		return err
	}
	if !enabledOther {
		return r.clearFeaturedForSurface(ctx, s.Scope, s.LibraryID, s.ID)
	}
	if _, err := r.query(ctx).Exec(ctx, `UPDATE page_sections SET featured=false, web_only=false, updated_at=NOW() WHERE id=$1`, s.ID); err != nil {
		return fmt.Errorf("demoting disabled hero: %w", err)
	}
	s.Featured = false
	s.WebOnly = false
	return nil
}

func (r *Repository) hasEnabledFeaturedOther(ctx context.Context, s *PageSection) (bool, error) {
	var enabledOther bool
	err := r.query(ctx).QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM page_sections
			WHERE scope=$1 AND library_id IS NOT DISTINCT FROM $2
			  AND featured AND enabled AND id <> $3
		)`, s.Scope, surfaceOf(s.Scope, s.LibraryID).libraryArg(), s.ID).Scan(&enabledOther)
	return enabledOther, err
}
func (r *Repository) Delete(ctx context.Context, id string) error {
	return r.mutate(ctx, rowMutation(id), func(ctx context.Context) error { return r.delete(ctx, id) })
}
func (r *Repository) DeleteIfRevision(ctx context.Context, id string, expected int64) error {
	m := rowMutation(id)
	m.expected = &expected
	return r.mutate(ctx, m, func(ctx context.Context) error { return r.delete(ctx, id) })
}

// UpdateHero updates s, which must be featured, and takes the hero banner
// from every other row on its page in the same transaction, even when s
// already was featured: a Starter Pack places its hero this way.
func (r *Repository) UpdateHero(ctx context.Context, s *PageSection) error {
	m := rowMutation(s.ID)
	m.incoming = []*PageSection{s}
	featured, webOnly := s.Featured, s.WebOnly
	return r.mutate(ctx, m, func(ctx context.Context) error {
		s.Featured, s.WebOnly = featured, webOnly
		if err := r.update(ctx, s); err != nil {
			return err
		}
		return r.keepSingleFeatured(ctx, s)
	})
}
func (r *Repository) DeleteGeneratedTemplateBundleFeaturedSections(ctx context.Context, bundleID string, libraryIDs []int) error {
	m := sectionMutation{where: `section_type=$1 AND config->>'generated_source'='template_bundle_featured' AND config->>'template_bundle'=$2 AND ((scope='library' AND library_id=ANY($3::bigint[])) OR (scope='home' AND config->>'library_id' ~ '^[0-9]+$' AND (config->>'library_id')::bigint=ANY($3::bigint[])))`, args: []any{SectionCollection, bundleID, libraryIDs}}
	return r.mutate(ctx, m, func(ctx context.Context) error {
		return r.deleteGeneratedTemplateBundleFeaturedSections(ctx, bundleID, libraryIDs)
	})
}

// RenameLibraryCollectionRows gives the admin rows that show a library
// collection its new name when they still carry the old one. A collection row
// is titled with the collection's name when it is added, so a title that still
// equals the old name follows the collection; any other title was typed and
// stays. The write locks the collection reference like every section writer,
// which advances the collection's revision when a row matches.
func (r *Repository) RenameLibraryCollectionRows(ctx context.Context, collectionID, oldTitle, newTitle string) error {
	oldTitle, newTitle = strings.TrimSpace(oldTitle), strings.TrimSpace(newTitle)
	if collectionID == "" || oldTitle == "" || newTitle == "" || oldTitle == newTitle {
		return nil
	}
	const where = `section_type=$1 AND config->>'library_collection_id'=$2 AND btrim(title)=$3`
	m := sectionMutation{where: where, args: []any{SectionCollection, collectionID, oldTitle}}
	return r.mutate(ctx, m, func(ctx context.Context) error {
		_, err := r.query(ctx).Exec(ctx, `UPDATE page_sections SET title=$4, updated_at=NOW() WHERE `+where,
			SectionCollection, collectionID, oldTitle, newTitle)
		return err
	})
}
func (r *Repository) ReorderScopeIfRevision(ctx context.Context, scope string, library *int, ids []string, expected int64) error {
	m := scopeMutation(scope, library)
	m.expected = &expected
	return r.mutate(ctx, m, func(ctx context.Context) error {
		rows, err := r.ListByScopeAll(ctx, scope, library)
		if err != nil {
			return err
		}
		expectedIDs := map[string]bool{}
		for _, row := range rows {
			expectedIDs[row.ID] = true
		}
		if len(ids) != len(expectedIDs) {
			return ErrSectionOrderMismatch
		}
		entries := make([]ReorderEntry, 0, len(ids))
		for i, id := range ids {
			if !expectedIDs[id] {
				return ErrSectionOrderMismatch
			}
			delete(expectedIDs, id)
			entries = append(entries, ReorderEntry{ID: id, Position: i})
		}
		return r.reorder(ctx, entries)
	})
}
func (r *Repository) SeedDefaults(ctx context.Context, scope string, library *int, defaults []*PageSection) error {
	m := scopeMutation(scope, library)
	m.incoming = defaults
	return r.mutate(ctx, m, func(ctx context.Context) error { return r.seedDefaults(ctx, scope, library, defaults) })
}
func (r *Repository) RestoreDefaults(ctx context.Context, scope string, library *int, defaults []*PageSection) ([]*PageSection, error) {
	return r.RestoreDefaultsWithProfileReset(ctx, scope, library, defaults, false)
}
func (r *Repository) RestoreDefaultsWithProfileReset(ctx context.Context, scope string, library *int, defaults []*PageSection, reset bool) ([]*PageSection, error) {
	return r.restoreMutation(ctx, scope, library, defaults, nil, reset)
}
func (r *Repository) RestoreDefaultsIfRevision(ctx context.Context, scope string, library *int, defaults []*PageSection, expected int64, reset bool) ([]*PageSection, error) {
	return r.restoreMutation(ctx, scope, library, defaults, &expected, reset)
}
func (r *Repository) restoreMutation(ctx context.Context, scope string, library *int, defaults []*PageSection, expected *int64, reset bool) (out []*PageSection, err error) {
	m := scopeMutation(scope, library)
	m.incoming = defaults
	m.freshIncoming = true
	m.expected = expected
	err = r.mutate(ctx, m, func(ctx context.Context) error {
		var e error
		out, e = r.restoreDefaults(ctx, scope, library, defaults)
		if e != nil {
			return e
		}
		if reset {
			key := ""
			if library != nil {
				key = strconv.Itoa(*library)
			}
			return r.ClearAllProfileOverrides(ctx, scope, key)
		}
		return nil
	})
	return
}
func (r *Repository) EnsureHomeContinueListeningSection(ctx context.Context) (out *PageSection, err error) {
	m := scopeMutation("home", nil)
	err = r.mutate(ctx, m, func(ctx context.Context) error {
		var e error
		out, e = r.ensureHomeContinueListeningSection(ctx)
		return e
	})
	return
}
func (r *Repository) CreateMany(ctx context.Context, rows []*PageSection) error {
	type rowFlags struct{ featured, webOnly bool }
	flags := make([]rowFlags, len(rows))
	for i, row := range rows {
		flags[i] = rowFlags{row.Featured, row.WebOnly}
	}
	return r.mutate(ctx, sectionMutation{incoming: rows}, func(ctx context.Context) error {
		for i, row := range rows {
			row.Featured, row.WebOnly = flags[i].featured, flags[i].webOnly
		}
		return r.createMany(ctx, rows)
	})
}

// SeedNewLibrarySections adds the rows a new library starts with where none
// exist: its library page defaults, its Recently Added rows on Home, and
// Continue Listening on Home for an audiobook library. Every step runs; the
// failures are joined.
func (r *Repository) SeedNewLibrarySections(ctx context.Context, libraryID int, name, libraryType string) error {
	var errs []error
	if err := r.SeedDefaults(ctx, "library", &libraryID, DefaultLibrarySectionsForType(&libraryID, libraryType)); err != nil {
		errs = append(errs, fmt.Errorf("seed default sections: %w", err))
	}
	if IsAudiobookLibraryType(libraryType) {
		if _, err := r.EnsureHomeContinueListeningSection(ctx); err != nil {
			errs = append(errs, fmt.Errorf("ensure home continue listening section: %w", err))
		}
	}
	if _, err := r.CreateGeneratedHomeLibraryRecentSections(ctx, libraryID, name, libraryType); err != nil {
		errs = append(errs, fmt.Errorf("seed generated home sections: %w", err))
	}
	return errors.Join(errs...)
}

func (r *Repository) CreateGeneratedHomeLibraryRecentSections(ctx context.Context, libraryID int, name, kind string) (out []*PageSection, err error) {
	m := scopeMutation("home", nil)
	err = r.mutate(ctx, m, func(ctx context.Context) error {
		var e error
		out, e = r.createGeneratedHomeLibraryRecentSections(ctx, libraryID, name, kind)
		return e
	})
	return
}
func (r *Repository) SyncGeneratedHomeLibraryRecentTitles(ctx context.Context, libraryID int, oldName, newName string) error {
	return r.mutate(ctx, scopeMutation("home", nil), func(ctx context.Context) error {
		return r.syncGeneratedHomeLibraryRecentTitles(ctx, libraryID, oldName, newName)
	})
}
func (r *Repository) DeleteGeneratedHomeLibraryRecentSections(ctx context.Context, libraryID int) error {
	return r.mutate(ctx, scopeMutation("home", nil), func(ctx context.Context) error { return r.deleteGeneratedHomeLibraryRecentSections(ctx, libraryID) })
}

// insertSectionInTx inserts s under its id when that is set and free, else
// under a new one.
func insertSectionInTx(ctx context.Context, tx pgx.Tx, s *PageSection) error {
	if s.ID != "" {
		var taken bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM page_sections WHERE id = $1)`, s.ID).Scan(&taken); err != nil {
			return err
		}
		if taken {
			s.ID = ""
		}
	}
	if s.ID == "" {
		id, err := idgen.NextID()
		if err != nil {
			return fmt.Errorf("generate section id: %w", err)
		}
		s.ID = id
	}
	if _, err := tx.Exec(ctx, `INSERT INTO page_sections (id, scope, library_id, position, section_type, title, featured, item_limit, config, enabled, web_only, title_key, title_args, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,NOW(),NOW())`,
		s.ID, s.Scope, s.LibraryID, s.Position, s.SectionType, s.Title, s.Featured, s.ItemLimit, s.Config, s.Enabled, s.WebOnly, s.TitleKey, s.TitleArgs); err != nil {
		return fmt.Errorf("creating section: %w", err)
	}
	return nil
}

// WriteSectionInTx creates s (create) or replaces the stored section with
// s's position, type, title, featured flag, item limit, configuration, and
// enabled flag, in the caller's transaction. A created section keeps s.ID
// when it is set and free, so a restore on the server that wrote it keeps
// the id profile overrides name. The collection references are locked as
// every section writer locks them, and a featured section is the only one
// on its surface. Revisions advance through the table's triggers.
func WriteSectionInTx(ctx context.Context, tx pgx.Tx, s *PageSection, create bool) error {
	if s.Config == nil {
		s.Config = json.RawMessage(`{}`)
	}
	// Locks are taken in Repository.attemptMutation's order, so an editor
	// and this write cannot each hold one the other waits for: collection
	// parents, then the section rows the write touches in id order, then
	// the scope revisions of their surfaces.
	var stored *PageSection
	var previous []string
	surfaces := []sectionSurface{surfaceOf(s.Scope, s.LibraryID)}
	if !create {
		var err error
		if stored, err = scanSection(tx.QueryRow(ctx, "SELECT "+sectionColumns+" FROM page_sections WHERE id = $1", s.ID)); err != nil {
			return err
		}
		previous = referencesOf([]*PageSection{stored})
		surfaces = append(surfaces, surfaceOf(stored.Scope, stored.LibraryID))
	}
	if err := catalog.LockLibraryCollectionReferences(ctx, tx, previous, referencesOf([]*PageSection{s})); err != nil {
		return err
	}
	if err := lockWrittenRows(ctx, tx, s, create, previous); err != nil {
		return err
	}
	if err := lockSurfaces(ctx, tx, surfaces); err != nil {
		return err
	}
	r := &Repository{}
	txCtx := context.WithValue(ctx, sectionTransactionKey{}, tx)
	if create {
		if err := insertSectionInTx(ctx, tx, s); err != nil {
			return err
		}
	} else {
		if err := r.update(txCtx, s); err != nil {
			return err
		}
		// update leaves the key alone, and the clearing trigger drops it
		// when the title changed. A written key goes back after the title,
		// which this statement does not change.
		if s.TitleKey != "" {
			if _, err := tx.Exec(ctx, `UPDATE page_sections SET title_key = $2, title_args = $3 WHERE id = $1`,
				s.ID, s.TitleKey, s.TitleArgs); err != nil {
				return fmt.Errorf("keying section title: %w", err)
			}
		}
	}
	if s.Featured {
		return r.clearFeaturedForSurface(txCtx, s.Scope, s.LibraryID, s.ID)
	}
	return nil
}

// lockWrittenRows locks, in id order, the rows WriteSectionInTx writes:
// the section itself unless it is new, and the sections a featured one
// unfeatures on its surface. A section whose collection references changed
// since previous was read is ErrReferencesChanged: its new parents are
// never locked under the section's row lock.
func lockWrittenRows(ctx context.Context, tx pgx.Tx, s *PageSection, create bool, previous []string) error {
	var ids []string
	if !create {
		ids = append(ids, s.ID)
	}
	if s.Featured {
		rows, err := tx.Query(ctx, `SELECT id FROM page_sections WHERE scope = $1 AND library_id IS NOT DISTINCT FROM $2 AND featured AND id <> $3`,
			s.Scope, surfaceOf(s.Scope, s.LibraryID).libraryArg(), s.ID)
		if err != nil {
			return err
		}
		featured, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		ids = append(ids, featured...)
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, "SELECT "+sectionColumns+" FROM page_sections WHERE id = ANY($1) ORDER BY id FOR UPDATE", ids)
	if err != nil {
		return err
	}
	locked, err := scanSections(rows)
	rows.Close()
	if err != nil {
		return err
	}
	for _, row := range locked {
		if row.ID != s.ID {
			continue
		}
		if current := referencesOf([]*PageSection{row}); !slices.Equal(current, previous) {
			return ErrReferencesChanged
		}
	}
	return nil
}

// lockSurfaces locks the scope revision rows of surfaces, in one sorted
// order, creating any that do not exist yet.
func lockSurfaces(ctx context.Context, tx pgx.Tx, surfaces []sectionSurface) error {
	surfaces = slices.Clone(surfaces)
	slices.SortFunc(surfaces, func(a, b sectionSurface) int {
		if a.scope < b.scope {
			return -1
		}
		if a.scope > b.scope {
			return 1
		}
		return a.library - b.library
	})
	surfaces = slices.Compact(surfaces)
	for _, surface := range surfaces {
		if _, err := tx.Exec(ctx, `INSERT INTO page_section_scope_revisions(scope,library_id) VALUES($1,$2) ON CONFLICT DO NOTHING`, surface.scope, surface.library); err != nil {
			return err
		}
		var revision int64
		if err := tx.QueryRow(ctx, `SELECT revision FROM page_section_scope_revisions WHERE scope=$1 AND library_id=$2 FOR UPDATE`, surface.scope, surface.library).Scan(&revision); err != nil {
			return err
		}
	}
	return nil
}
