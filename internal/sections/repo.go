package sections

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/idgen"
	"github.com/Silo-Server/silo-server/internal/tv"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// ErrSectionNotFound is returned when a section cannot be found.
var ErrSectionNotFound = errors.New("section not found")

// ReorderEntry represents a section ID and its new position.
type ReorderEntry struct {
	ID       string `json:"id"`
	Position int    `json:"position"`
}

// Repository provides CRUD operations on admin-defined page_sections.
type Repository struct {
	pool *pgxpool.Pool
}

// NewRepository creates a new section Repository.
func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{pool: pool}
}

const sectionColumns = `id, scope, library_id, position, section_type, title, featured,
	item_limit, config, enabled, web_only, title_key, title_args, created_at, updated_at`

func scanSection(row pgx.Row) (*PageSection, error) {
	var s PageSection
	err := row.Scan(
		&s.ID, &s.Scope, &s.LibraryID, &s.Position, &s.SectionType, &s.Title,
		&s.Featured, &s.ItemLimit, &s.Config, &s.Enabled, &s.WebOnly, &s.TitleKey, &s.TitleArgs, &s.CreatedAt, &s.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrSectionNotFound
		}
		return nil, fmt.Errorf("scanning section: %w", err)
	}
	return &s, nil
}

func scanSections(rows pgx.Rows) ([]*PageSection, error) {
	var result []*PageSection
	for rows.Next() {
		var s PageSection
		err := rows.Scan(
			&s.ID, &s.Scope, &s.LibraryID, &s.Position, &s.SectionType, &s.Title,
			&s.Featured, &s.ItemLimit, &s.Config, &s.Enabled, &s.WebOnly, &s.TitleKey, &s.TitleArgs, &s.CreatedAt, &s.UpdatedAt,
		)
		if err != nil {
			return nil, fmt.Errorf("scanning section row: %w", err)
		}
		result = append(result, &s)
	}
	return result, rows.Err()
}

// Create inserts a new section and returns it.
func (r *Repository) create(ctx context.Context, s *PageSection) (*PageSection, error) {
	id, err := idgen.NextID()
	if err != nil {
		return nil, fmt.Errorf("generate section id: %w", err)
	}
	s.ID = id
	if s.Config == nil {
		s.Config = json.RawMessage(`{}`)
	}

	query := fmt.Sprintf(`INSERT INTO page_sections (%s) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,NOW(),NOW())
		RETURNING %s`, sectionColumns, sectionColumns)

	return scanSection(r.query(ctx).QueryRow(ctx, query,
		s.ID, s.Scope, s.LibraryID, s.Position, s.SectionType, s.Title,
		s.Featured, s.ItemLimit, s.Config, s.Enabled, s.WebOnly, s.TitleKey, s.TitleArgs,
	))
}

// GetByID returns a single section by ID.
func (r *Repository) GetByID(ctx context.Context, id string) (*PageSection, error) {
	query := fmt.Sprintf("SELECT %s FROM page_sections WHERE id = $1", sectionColumns)
	return scanSection(r.query(ctx).QueryRow(ctx, query, id))
}

// ListByScope returns all enabled sections for a scope, ordered by position.
func (r *Repository) ListByScope(ctx context.Context, scope string, libraryID *int) ([]*PageSection, error) {
	var query string
	var args []any

	if scope == "library" && libraryID != nil {
		query = fmt.Sprintf("SELECT %s FROM page_sections WHERE scope = $1 AND library_id = $2 AND enabled = true ORDER BY position ASC, id ASC", sectionColumns)
		args = []any{scope, *libraryID}
	} else {
		query = fmt.Sprintf("SELECT %s FROM page_sections WHERE scope = $1 AND library_id IS NULL AND enabled = true ORDER BY position ASC, id ASC", sectionColumns)
		args = []any{scope}
	}

	rows, err := r.query(ctx).Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing sections: %w", err)
	}
	defer rows.Close()

	return scanSections(rows)
}

// ListByScopeAll returns all sections (including disabled) for admin views.
func (r *Repository) ListByScopeAll(ctx context.Context, scope string, libraryID *int) ([]*PageSection, error) {
	var query string
	var args []any

	if scope == "library" && libraryID != nil {
		query = fmt.Sprintf("SELECT %s FROM page_sections WHERE scope = $1 AND library_id = $2 ORDER BY position ASC, id ASC", sectionColumns)
		args = []any{scope, *libraryID}
	} else {
		query = fmt.Sprintf("SELECT %s FROM page_sections WHERE scope = $1 AND library_id IS NULL ORDER BY position ASC, id ASC", sectionColumns)
		args = []any{scope}
	}

	rows, err := r.query(ctx).Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing all sections: %w", err)
	}
	defer rows.Close()

	return scanSections(rows)
}

// ListTrendingDiscoverConfigs returns the config JSON of every enabled
// trending_discover section across all scopes and libraries. The trending
// refresh task uses this to discover which (source, window) combinations need a
// snapshot, so dormant configs (no enabled sections) trigger zero upstream work.
func (r *Repository) ListTrendingDiscoverConfigs(ctx context.Context) ([]json.RawMessage, error) {
	rows, err := r.query(ctx).Query(ctx, `
		SELECT config FROM page_sections
		WHERE section_type = $1 AND enabled = true`, string(SectionTrendingDiscover))
	if err != nil {
		return nil, fmt.Errorf("listing trending_discover configs: %w", err)
	}
	defer rows.Close()

	var out []json.RawMessage
	for rows.Next() {
		var cfg json.RawMessage
		if err := rows.Scan(&cfg); err != nil {
			return nil, fmt.Errorf("scanning trending_discover config: %w", err)
		}
		out = append(out, cfg)
	}
	return out, rows.Err()
}

// ListEnabledSections returns the enabled sections of one type with their
// identities, so profile overrides can contribute their effective configs.
func (r *Repository) ListEnabledSections(ctx context.Context, sectionType SectionType) ([]*PageSection, error) {
	rows, err := r.query(ctx).Query(ctx, fmt.Sprintf(`
		SELECT %s FROM page_sections
		WHERE section_type = $1 AND enabled = true`, sectionColumns), string(sectionType))
	if err != nil {
		return nil, fmt.Errorf("listing %s sections: %w", sectionType, err)
	}
	defer rows.Close()
	return scanSections(rows)
}

// Update modifies an existing section.
func (r *Repository) update(ctx context.Context, s *PageSection) error {
	query := `UPDATE page_sections SET
		position = $2, section_type = $3, title = $4, featured = $5,
		item_limit = $6, config = $7, enabled = $8, web_only = $9, updated_at = NOW()
		WHERE id = $1`

	tag, err := r.query(ctx).Exec(ctx, query,
		s.ID, s.Position, s.SectionType, s.Title, s.Featured,
		s.ItemLimit, s.Config, s.Enabled, s.WebOnly,
	)
	if err != nil {
		return fmt.Errorf("updating section: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrSectionNotFound
	}
	return nil
}

// ClearFeaturedForSurface unsets featured on every other section in the same
// home or library surface. This keeps the hero invariant owned by the backend.
// web_only goes with featured, so a row that stops being the hero goes back
// to every client.
func (r *Repository) clearFeaturedForSurface(ctx context.Context, scope string, libraryID *int, exceptID string) error {
	var libraryArg any
	if libraryID != nil {
		libraryArg = *libraryID
	}
	_, err := r.query(ctx).Exec(ctx, `
		UPDATE page_sections
		SET featured = false, web_only = false, updated_at = NOW()
		WHERE scope = $1
		  AND library_id IS NOT DISTINCT FROM $2
		  AND featured = true
		  AND ($3 = '' OR id <> $3)
	`, scope, libraryArg, exceptID)
	if err != nil {
		return fmt.Errorf("clearing featured sections: %w", err)
	}
	return nil
}

// GetGeneratedTemplateBundleFeaturedSection returns the generated featured
// collection section for a template bundle surface, if one already exists.
func (r *Repository) GetGeneratedTemplateBundleFeaturedSection(ctx context.Context, bundleID, scope string, libraryID *int) (*PageSection, error) {
	var libraryArg any
	if libraryID != nil {
		libraryArg = *libraryID
	}
	query := fmt.Sprintf(`
		SELECT %s
		FROM page_sections
		WHERE scope = $1
		  AND library_id IS NOT DISTINCT FROM $2
		  AND section_type = $3
		  AND config->>'generated_source' = 'template_bundle_featured'
		  AND config->>'template_bundle' = $4
		ORDER BY created_at ASC
		LIMIT 1
	`, sectionColumns)
	return scanSection(r.query(ctx).QueryRow(ctx, query, scope, libraryArg, SectionCollection, bundleID))
}

// DeleteGeneratedTemplateBundleFeaturedSections removes generated featured
// sections tied to selected libraries so bundle collection replacement is not
// blocked by stale generated section references. Scoped to a specific
// bundleID — featured sections produced by sibling bundles in the same
// libraries are left intact so multi-bundle setups coexist cleanly.
func (r *Repository) deleteGeneratedTemplateBundleFeaturedSections(ctx context.Context, bundleID string, libraryIDs []int) error {
	if len(libraryIDs) == 0 {
		return nil
	}
	before, err := r.ListByScopeAll(ctx, scopeHome, nil)
	if err != nil {
		return err
	}
	_, err = r.query(ctx).Exec(ctx, `
		DELETE FROM page_sections
		WHERE section_type = $1
		  AND config->>'generated_source' = 'template_bundle_featured'
		  AND config->>'template_bundle' = $2
		  AND (
		    (scope = 'library' AND library_id = ANY($3::bigint[]))
		    OR (
		      scope = 'home'
		      AND config->>'library_id' ~ '^[0-9]+$'
		      AND (config->>'library_id')::bigint = ANY($3::bigint[])
		    )
		  )
	`, SectionCollection, bundleID, libraryIDs)
	if err != nil {
		return fmt.Errorf("deleting generated template bundle featured sections: %w", err)
	}
	return r.moveOnNowRows(ctx, before)
}

// Delete removes a section by ID.
func (r *Repository) delete(ctx context.Context, id string) error {
	section, err := r.GetByID(ctx, id)
	if err != nil {
		return err
	}
	var before []*PageSection
	if section.Scope == scopeHome {
		if before, err = r.ListByScopeAll(ctx, scopeHome, nil); err != nil {
			return err
		}
	}
	tag, err := r.query(ctx).Exec(ctx, "DELETE FROM page_sections WHERE id = $1", id)
	if err != nil {
		return fmt.Errorf("deleting section: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrSectionNotFound
	}
	if section.Scope != scopeHome {
		return nil
	}
	return r.moveOnNowRows(ctx, before)
}

// moveOnNowRows keeps the administrator's On Now rows in place after a delete
// of Home sections: those after a deleted section go after the nearest one
// before it that is left and turned on, or to the top. before is the page as it
// stood.
func (r *Repository) moveOnNowRows(ctx context.Context, before []*PageSection) error {
	after, err := r.ListByScopeAll(ctx, scopeHome, nil)
	if err != nil {
		return err
	}
	left := make(map[string]bool, len(after))
	for _, s := range after {
		left[s.ID] = true
	}
	to := map[string]*string{}
	var page []string
	var shown *string // the last section so far that is left and turned on
	for _, s := range before {
		switch {
		case !left[s.ID]:
			to[s.ID] = shown
		case s.Enabled:
			shown = &s.ID
		default:
			continue // Home leaves it out, and shows the rows after it at the top
		}
		page = append(page, s.ID)
	}
	return tv.MoveAdminHomeRows(ctx, sectionTransaction(ctx), page, to)
}

// lastShownSection is the last section that is turned on, for an On Now row
// to stand after: Home leaves out the others, and a row after one of them
// would stand at the top. It is nil when none is.
func lastShownSection(sections []*PageSection) *string {
	for _, s := range slices.Backward(sections) {
		if s.Enabled {
			return &s.ID
		}
	}
	return nil
}

func sectionIDs(sections []*PageSection) []string {
	ids := make([]string, len(sections))
	for i, s := range sections {
		ids[i] = s.ID
	}
	return ids
}

// LibraryCollectionReference is an admin Home or library page row that shows
// a library collection. PageRowCount is the number of rows, turned off ones
// included, on the page that holds it.
type LibraryCollectionReference struct {
	PageSection
	PageRowCount int
}

// LibraryCollectionReferenceCount counts the admin page rows that show one
// library collection. Home counts the turned-on rows on the Home page, the
// ones viewers see. Total counts every row on Home and library pages, turned
// off ones included, because each of them blocks a delete.
type LibraryCollectionReferenceCount struct {
	Home  int
	Total int
}

// ListLibraryCollectionReferences lists the admin page rows whose config
// points at the given library collection: Home rows first, then library pages
// by library, each in page order. It reads page_sections only, so rows a
// profile added to its own Home are not listed.
func (r *Repository) ListLibraryCollectionReferences(ctx context.Context, collectionID string) ([]LibraryCollectionReference, error) {
	rows, err := r.query(ctx).Query(ctx, `
		SELECT s.id, s.scope, s.library_id, s.position, s.section_type, s.title, s.featured,
			s.item_limit, s.config, s.enabled, s.web_only, s.created_at, s.updated_at,
			(SELECT COUNT(*) FROM page_sections p
			 WHERE p.scope = s.scope AND p.library_id IS NOT DISTINCT FROM s.library_id)
		FROM page_sections s
		WHERE `+catalog.SectionConfigReferencesCollection("s.config", "$1")+`
		ORDER BY s.scope <> 'home', s.library_id, s.position, s.id`, collectionID)
	if err != nil {
		return nil, fmt.Errorf("listing library collection section references: %w", err)
	}
	defer rows.Close()
	out := []LibraryCollectionReference{}
	for rows.Next() {
		var ref LibraryCollectionReference
		s := &ref.PageSection
		if err := rows.Scan(
			&s.ID, &s.Scope, &s.LibraryID, &s.Position, &s.SectionType, &s.Title,
			&s.Featured, &s.ItemLimit, &s.Config, &s.Enabled, &s.WebOnly, &s.CreatedAt, &s.UpdatedAt,
			&ref.PageRowCount,
		); err != nil {
			return nil, fmt.Errorf("scanning library collection section reference: %w", err)
		}
		out = append(out, ref)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing library collection section references: %w", err)
	}
	return out, nil
}

// CountLibraryCollectionReferencesByID counts, in one query, the admin page
// rows that show each of the given library collections. A collection no row
// shows has no entry.
func (r *Repository) CountLibraryCollectionReferencesByID(ctx context.Context, collectionIDs []string) (map[string]LibraryCollectionReferenceCount, error) {
	out := make(map[string]LibraryCollectionReferenceCount)
	if len(collectionIDs) == 0 {
		return out, nil
	}
	rows, err := r.query(ctx).Query(ctx, `
		SELECT ref.id, COUNT(*) FILTER (WHERE s.scope = 'home' AND s.enabled), COUNT(*)
		FROM page_sections s
		CROSS JOIN LATERAL `+catalog.SectionConfigCollectionIDs("s.config")+` ref
		WHERE ref.id = ANY($1::text[])
		GROUP BY 1`, collectionIDs)
	if err != nil {
		return nil, fmt.Errorf("counting library collection section references: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var count LibraryCollectionReferenceCount
		if err := rows.Scan(&id, &count.Home, &count.Total); err != nil {
			return nil, fmt.Errorf("scanning library collection section reference count: %w", err)
		}
		out[id] = count
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("counting library collection section references: %w", err)
	}
	return out, nil
}

// Reorder updates positions for multiple sections in a transaction.
func (r *Repository) reorder(ctx context.Context, entries []ReorderEntry) error {
	tx := sectionTransaction(ctx)

	for _, e := range entries {
		if _, err := tx.Exec(ctx, "UPDATE page_sections SET position = $1, updated_at = NOW() WHERE id = $2", e.Position, e.ID); err != nil {
			return fmt.Errorf("reordering section %s: %w", e.ID, err)
		}
	}

	return nil
}

// SeedDefaults inserts default sections for a scope if none exist yet.
// It is idempotent — if any sections already exist for the scope+library, it is a no-op.
func (r *Repository) seedDefaults(ctx context.Context, scope string, libraryID *int, defaults []*PageSection) error {
	existing, err := r.ListByScopeAll(ctx, scope, libraryID)
	if err != nil {
		return fmt.Errorf("checking existing sections: %w", err)
	}
	if len(existing) > 0 {
		return nil
	}
	for _, d := range defaults {
		s := *d // copy so Create can mutate ID
		if _, err := r.Create(ctx, &s); err != nil {
			return fmt.Errorf("seeding default section %q: %w", d.Title, err)
		}
	}
	return nil
}

// RestoreDefaults replaces all sections for a scope+library with the given defaults.
// It deletes existing sections and inserts the defaults in a single transaction.
// The administrator's On Now rows are kept: on Home, those after a replaced
// section go after the last default, and those at the top stay there.
func (r *Repository) restoreDefaults(ctx context.Context, scope string, libraryID *int, defaults []*PageSection) ([]*PageSection, error) {
	tx := sectionTransaction(ctx)
	before, err := r.ListByScopeAll(ctx, scope, libraryID)
	if err != nil {
		return nil, err
	}

	// Delete existing sections for this scope+library.
	if libraryID != nil {
		_, err = tx.Exec(ctx, "DELETE FROM page_sections WHERE scope = $1 AND library_id = $2", scope, *libraryID)
	} else {
		_, err = tx.Exec(ctx, "DELETE FROM page_sections WHERE scope = $1 AND library_id IS NULL", scope)
	}
	if err != nil {
		return nil, fmt.Errorf("deleting existing sections: %w", err)
	}

	// Insert defaults.
	var created []*PageSection
	for _, d := range defaults {
		id, err := idgen.NextID()
		if err != nil {
			return nil, fmt.Errorf("generating section id: %w", err)
		}
		cfg := d.Config
		if cfg == nil {
			cfg = json.RawMessage(`{}`)
		}
		query := fmt.Sprintf(`INSERT INTO page_sections (%s) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,NOW(),NOW())
			RETURNING %s`, sectionColumns, sectionColumns)
		s, err := scanSection(tx.QueryRow(ctx, query,
			id, d.Scope, d.LibraryID, d.Position, d.SectionType, d.Title,
			d.Featured, d.ItemLimit, cfg, d.Enabled, d.WebOnly, d.TitleKey, d.TitleArgs,
		))
		if err != nil {
			return nil, fmt.Errorf("inserting default section %q: %w", d.Title, err)
		}
		created = append(created, s)
	}

	if scope == scopeHome {
		to := make(map[string]*string, len(before))
		for _, s := range before {
			to[s.ID] = lastShownSection(created)
		}
		if err := tv.MoveAdminHomeRows(ctx, tx, sectionIDs(before), to); err != nil {
			return nil, err
		}
	}

	return created, nil
}

// ClearAllProfileOverrides removes section overrides for ALL users for a given scope+library.
// This is an admin-level operation used when restoring default sections.
func (r *Repository) ClearAllProfileOverrides(ctx context.Context, scope, libraryID string) error {
	key := fmt.Sprintf("section_overrides:%s:%s", scope, libraryID)
	_, err := r.query(ctx).Exec(ctx, "DELETE FROM user_settings WHERE key = $1", key)
	if err != nil {
		return fmt.Errorf("clearing profile overrides: %w", err)
	}
	return nil
}

func (r *Repository) listGeneratedHomeLibraryRecentSections(ctx context.Context, libraryID int) ([]*PageSection, error) {
	sections, err := r.ListByScopeAll(ctx, "home", nil)
	if err != nil {
		return nil, err
	}

	result := make([]*PageSection, 0, 2)
	for _, section := range sections {
		if IsGeneratedHomeLibraryRecentSection(section, libraryID) {
			result = append(result, section)
		}
	}
	return result, nil
}

func (r *Repository) nextHomePosition(ctx context.Context) (int, error) {
	sections, err := r.ListByScopeAll(ctx, "home", nil)
	if err != nil {
		return 0, err
	}

	maxPosition := -1
	for _, section := range sections {
		if section.Position > maxPosition {
			maxPosition = section.Position
		}
	}
	return maxPosition + 1, nil
}

func (r *Repository) createGeneratedHomeLibraryRecentSections(ctx context.Context, libraryID int, libraryName, libraryType string) ([]*PageSection, error) {
	if IsVideoLibraryType(libraryType) {
		home, err := r.ListByScopeAll(ctx, "home", nil)
		if err != nil {
			return nil, fmt.Errorf("listing home sections: %w", err)
		}
		// Enabled home Recently Added rows covering this library's types
		// (the split default rows, or a combined row from older defaults)
		// already show the new library. Homes without them, or whose admin
		// disabled them, still get per-library rows.
		if hasEnabledHomeRecentlyAddedCovering(home, libraryType) {
			return nil, nil
		}
	}

	existing, err := r.listGeneratedHomeLibraryRecentSections(ctx, libraryID)
	if err != nil {
		return nil, fmt.Errorf("listing generated home sections: %w", err)
	}

	existingByKind := make(map[string]*PageSection, len(existing))
	for _, section := range existing {
		if kind := generatedHomeLibraryRecentKindForSection(section); kind != "" {
			existingByKind[kind] = section
		}
	}

	position, err := r.nextHomePosition(ctx)
	if err != nil {
		return nil, fmt.Errorf("loading next home section position: %w", err)
	}

	created := make([]*PageSection, 0, 2)
	for _, section := range generatedHomeLibraryRecentDefaults(libraryID, libraryName, libraryType) {
		kind := generatedHomeLibraryRecentKindForSection(section)
		if kind == generatedHomeLibraryRecentKindReleasedEpisodes {
			if _, ok := existingByKind[generatedHomeLibraryRecentKindReleased]; ok {
				continue
			}
		}
		if _, ok := existingByKind[kind]; ok {
			continue
		}
		section.Position = position
		createdSection, createErr := r.Create(ctx, section)
		if createErr != nil {
			return nil, fmt.Errorf("creating generated home section %q: %w", section.Title, createErr)
		}
		created = append(created, createdSection)
		position++
	}

	return created, nil
}

func (r *Repository) ensureHomeContinueListeningSection(ctx context.Context) (*PageSection, error) {
	tx := sectionTransaction(ctx)
	var err error

	var existingID string
	err = tx.QueryRow(ctx, `
		SELECT id
		FROM page_sections
		WHERE scope = 'home'
		  AND library_id IS NULL
		  AND section_type = $1
		  AND (
		    config->>'continue_type' = $2
		    OR config->>'filter_type' = 'audiobook'
		    OR config->>'media_scope' = 'audiobook'
		  )
		ORDER BY position ASC, id ASC
		LIMIT 1
	`, SectionContinueWatching, ContinueTypeListening).Scan(&existingID)
	if err == nil {
		return nil, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("checking home continue listening section: %w", err)
	}

	insertPosition, err := continueListeningInsertPosition(ctx, tx)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE page_sections
		SET position = position + 1, updated_at = NOW()
		WHERE scope = 'home'
		  AND library_id IS NULL
		  AND position >= $1
	`, insertPosition); err != nil {
		return nil, fmt.Errorf("shifting home sections: %w", err)
	}

	id, err := idgen.NextID()
	if err != nil {
		return nil, fmt.Errorf("generate section id: %w", err)
	}
	query := fmt.Sprintf(`INSERT INTO page_sections (%s) VALUES ($1,'home',NULL,$2,$3,$4,false,20,$5,true,false,$6,NULL,NOW(),NOW())
		RETURNING %s`, sectionColumns, sectionColumns)
	created, err := scanSection(tx.QueryRow(ctx, query,
		id,
		insertPosition,
		SectionContinueWatching,
		titleContinueListening,
		ContinueTypeConfig(ContinueTypeListening),
		defaultTitleKeys[titleContinueListening],
	))
	if err != nil {
		return nil, fmt.Errorf("creating home continue listening section: %w", err)
	}

	return created, nil
}

type homeSectionPositionRow struct {
	Position    int
	SectionType SectionType
	Config      json.RawMessage
}

type queryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func continueListeningInsertPosition(ctx context.Context, q queryer) (int, error) {
	rows, err := q.Query(ctx, `
		SELECT position, section_type, config
		FROM page_sections
		WHERE scope = 'home'
		  AND library_id IS NULL
		ORDER BY position ASC, id ASC
	`)
	if err != nil {
		return 0, fmt.Errorf("listing home section positions: %w", err)
	}
	defer rows.Close()

	insertPosition := 0
	foundWatching := false
	for rows.Next() {
		var row homeSectionPositionRow
		if err := rows.Scan(&row.Position, &row.SectionType, &row.Config); err != nil {
			return 0, fmt.Errorf("scanning home section position: %w", err)
		}
		if foundWatching {
			if row.SectionType != SectionContinueWatching {
				break
			}
			insertPosition = row.Position + 1
			continue
		}
		insertPosition = row.Position + 1
		if row.SectionType == SectionContinueWatching && ContinueTypeFromConfig(row.Config) == ContinueTypeWatching {
			foundWatching = true
		}
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterating home section positions: %w", err)
	}
	return insertPosition, nil
}

func (r *Repository) syncGeneratedHomeLibraryRecentTitles(ctx context.Context, libraryID int, oldLibraryName, newLibraryName string) error {
	sections, err := r.listGeneratedHomeLibraryRecentSections(ctx, libraryID)
	if err != nil {
		return fmt.Errorf("listing generated home sections: %w", err)
	}

	// A row keyed as a generated library row still holds the server's
	// title, whatever English wrote it, so it takes the library's current
	// name. Reading that name here, rather than trusting this rename's,
	// keeps a rename that lost a race from undoing a newer one, and lets
	// the next rename repair a row an earlier sync missed. Other rows keep
	// the text check against the old name.
	var currentName string
	if err := r.query(ctx).QueryRow(ctx, `SELECT name FROM media_folders WHERE id = $1`, libraryID).Scan(&currentName); err != nil {
		return fmt.Errorf("reading library %d name: %w", libraryID, err)
	}
	for _, section := range sections {
		keyed := section.TitleKey != "" && section.TitleKey == generatedHomeLibraryRecentTitleKey(section)
		name := newLibraryName
		switch {
		case keyed && section.TitleArgs[titleArgLibrary] == currentName:
			continue
		case keyed:
			name = currentName
		case !ShouldSyncGeneratedHomeLibraryRecentTitle(section, oldLibraryName):
			continue
		}
		section.Title = GeneratedHomeLibraryRecentSyncedTitle(section, name)
		if err := r.Update(ctx, section); err != nil {
			return fmt.Errorf("updating generated home section %s: %w", section.ID, err)
		}
		if !keyed {
			continue
		}
		// The update changed the title, so the table's trigger cleared the
		// key; the new title is still the server's, with the new name.
		if _, err := r.query(ctx).Exec(ctx, `UPDATE page_sections SET title_key = $2, title_args = $3 WHERE id = $1`,
			section.ID, section.TitleKey, map[string]string{titleArgLibrary: name}); err != nil {
			return fmt.Errorf("keying generated home section %s: %w", section.ID, err)
		}
	}

	return nil
}

func (r *Repository) deleteGeneratedHomeLibraryRecentSections(ctx context.Context, libraryID int) error {
	sections, err := r.listGeneratedHomeLibraryRecentSections(ctx, libraryID)
	if err != nil {
		return fmt.Errorf("listing generated home sections: %w", err)
	}

	for _, section := range sections {
		if err := r.Delete(ctx, section.ID); err != nil && !errors.Is(err, ErrSectionNotFound) {
			return fmt.Errorf("deleting generated home section %s: %w", section.ID, err)
		}
	}

	return nil
}

// CreateMany inserts multiple sections in a single transaction. If any insert
// fails the entire batch is rolled back. Each row gets a fresh ID, and
// position is computed as MAX(position)+1 within the same scope/library_id.
func (r *Repository) createMany(ctx context.Context, rows []*PageSection) error {
	if len(rows) == 0 {
		return nil
	}
	tx := sectionTransaction(ctx)

	for _, row := range rows {
		id, err := idgen.NextID()
		if err != nil {
			return fmt.Errorf("generate section id: %w", err)
		}
		row.ID = id
		if row.Config == nil {
			row.Config = json.RawMessage(`{}`)
		}
		if _, err := tx.Exec(ctx, `
            INSERT INTO page_sections (id, scope, library_id, position, section_type, title, featured, item_limit, config, enabled, created_at, updated_at)
            VALUES ($1, $2, $3,
                COALESCE((SELECT MAX(position)+1 FROM page_sections WHERE scope = $2 AND library_id IS NOT DISTINCT FROM $3), 0),
                $4, $5, $6, $7, $8, $9, NOW(), NOW())`,
			row.ID, row.Scope, row.LibraryID,
			row.SectionType, row.Title, row.Featured, row.ItemLimit, row.Config, row.Enabled,
		); err != nil {
			return fmt.Errorf("inserting section: %w", err)
		}
	}
	return nil
}

// CanResetAllProfileOverrides checks the whole-provider guarantee against the
// pool used by the atomic definition and override reset.
func (r *Repository) CanResetAllProfileOverrides(provider userstore.UserStoreProvider) bool {
	capability, ok := provider.(userstore.SectionProfileResetProvider)
	return r != nil && ok && capability.SupportsAtomicSectionProfileReset(r.pool)
}
