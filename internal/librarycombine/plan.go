// Package librarycombine combines two books libraries into one. The target
// keeps its ID, name, settings and rows. The source's folders, files and books
// move to it with everything Silo knows about them, and the source goes.
//
// An administrator reads a Plan first, and Begin takes only the revision of the
// plan they read. Run then does the work in short transactions. A run that
// stops leaves each book in one of the two libraries, and the next goes on from
// there.
package librarycombine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/bookworks"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/librarykind"
	"github.com/Silo-Server/silo-server/internal/scanqueue"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// JobType is the type of the admin job that runs a combine. Its payload holds
// combine_id.
const JobType = "combine_libraries"

// Service plans and runs combines.
type Service struct {
	pool   *pgxpool.Pool
	stores userstore.UserStoreProvider
	books  *bookworks.Service
	// Search, when set, keeps the search index up to date as the books move.
	Search bookworks.SearchIndex
	// batch is how many books move in one transaction.
	batch int
}

func NewService(pool *pgxpool.Pool, stores userstore.UserStoreProvider, books *bookworks.Service) *Service {
	return &Service{pool: pool, stores: stores, books: books, batch: 100}
}

type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Plan is what a combine will do. It holds no text for people: each app words
// and translates it.
type Plan struct {
	Target Library `json:"target"`
	Source Library `json:"source"`
	// BookFormats are the formats that the combined library shows.
	BookFormats  []string      `json:"book_formats"`
	Consequences []Consequence `json:"consequences"`
	// Revision names exactly this plan.
	Revision string `json:"-"`
	// Interrupted is set for a combine that began and stopped. The plan is the
	// one it began with.
	Interrupted bool `json:"-"`
}

// Library is one of the two libraries before the combine.
type Library struct {
	ID          int      `json:"id"`
	Name        string   `json:"name"`
	Paths       []string `json:"paths"`
	BookFormats []string `json:"book_formats"`
	Enabled     bool     `json:"enabled"`
	// Books counts a book once, however many editions of it the library shows.
	Books      int `json:"books"`
	Audiobooks int `json:"audiobooks"`
	Ebooks     int `json:"ebooks"`

	hidden map[string]int // by format
	// settings are those that a books library uses, as text.
	settings  map[string]string
	hasPoster bool
}

func (l Library) shows(format string) bool { return slices.Contains(l.BookFormats, format) }

// Consequence is one thing that changes, or that an administrator may expect
// to change and does not.
type Consequence struct {
	Type string `json:"type"`
	// Count is the number of what Type names: accounts, books, rows and so on.
	Count int `json:"count"`
	// Library is the one of the two that it concerns: LibrarySource or
	// LibraryTarget.
	Library  string   `json:"library,omitempty"`
	Format   string   `json:"format,omitempty"`
	Reason   string   `json:"reason,omitempty"`
	Settings []string `json:"settings,omitempty"`
}

const (
	LibrarySource = "source"
	LibraryTarget = "target"

	ReasonFormatOn        = "format_switched_on"
	ReasonLibraryDisabled = "library_disabled"
)

// The types of consequences. For the first four, Library is the one of the two
// that they can see now. They will see neither.
const (
	AccountsLoseAccess    = "accounts_lose_access"
	GroupsLoseAccess      = "groups_lose_access"
	ProfilesLoseAccess    = "profiles_lose_access"
	InvitationsLoseAccess = "invitations_lose_access"
	// ProfilesHideLibrary are profiles that hid one of the two from
	// themselves, and will have hidden the combined one.
	ProfilesHideLibrary = "profiles_hide_library"
	// PoliciesToReview are access policies written by an administrator that
	// may name one of the two. They stay as they are.
	PoliciesToReview = "policies_to_review"

	BooksInBoth        = "books_in_both"
	BooksBecomeVisible = "books_become_visible"
	BooksBecomeHidden  = "books_become_hidden"
	BooksStayHidden    = "books_stay_hidden"

	HomeRowsUpdated = "home_rows_updated"
	HomeRowsRemoved = "home_rows_removed"
	// LibraryRowsRemoved are rows of the source's page that the target's has.
	LibraryRowsMoved   = "library_rows_moved"
	LibraryRowsRemoved = "library_rows_removed"
	CollectionsMoved   = "collections_moved"
	// CollectionsRemoved are collections that Silo keeps for both libraries.
	CollectionsRemoved  = "collections_removed"
	PersonalCollections = "personal_collections_updated"
	// RulesWidened are rows and collections limited to one of the two. They
	// will take books of the other as well.
	RulesWidened = "rules_widened"

	// ProvidersMoved: the metadata providers of a format come from the source.
	// ProvidersRemoved: the source's differ from the target's, and go.
	ProvidersMoved   = "providers_moved"
	ProvidersRemoved = "providers_removed"
	// LibrarySettingsRemoved names the settings of the source that differ.
	LibrarySettingsRemoved = "library_settings_removed"
	// ProfileSettingsRemoved: where a profile chose something for both
	// libraries, its choice for the target stays.
	ProfileSettingsMoved   = "profile_settings_moved"
	ProfileSettingsRemoved = "profile_settings_removed"
)

// The reasons of a Refusal.
const (
	RefusedSameLibrary = "same_library"
	RefusedNotBooks    = "not_a_books_library"
	RefusedOverlap     = "folders_overlap"
	RefusedScanning    = "library_scanning"
	RefusedRefreshing  = "library_refreshing"
	RefusedDeleting    = "library_deleting"
	RefusedCombining   = "library_combining"
	RefusedOutdated    = "preview_outdated"
)

// Refusal says why two libraries cannot be combined, or not now.
type Refusal struct {
	Reason string
	// LibraryID is the library it is about, 0 for both.
	LibraryID int
}

func (r *Refusal) Error() string {
	return "the libraries cannot be combined: " + strings.ReplaceAll(r.Reason, "_", " ")
}

// planner collects a plan, and in seen what the counts were made of. The
// revision covers both, so that a plan for one account does not stand for
// another.
type planner struct {
	*Service
	plan Plan
	m    mapping
	seen []string
	// widened counts what was limited to one of the two libraries.
	widened int
}

func (p *planner) add(c Consequence) {
	if c.Count > 0 {
		p.plan.Consequences = append(p.plan.Consequences, c)
	}
}

func (p *planner) note(kind string, id any) { p.seen = append(p.seen, fmt.Sprint(kind, ":", id)) }

// Preview returns what combining the source into the target would do. It
// returns a *Refusal, or catalog.ErrFolderNotFound, when they cannot be
// combined.
func (s *Service) Preview(ctx context.Context, target, source int) (*Plan, error) {
	begun, err := s.interrupted(ctx, s.pool, target, source)
	if err != nil || begun != nil {
		return planOf(begun), err
	}
	p := &planner{Service: s, plan: Plan{Consequences: []Consequence{}}, m: mapping{source: source, target: target}}
	if p.plan.Target, p.plan.Source, err = check(ctx, s.pool, target, source); err != nil {
		return nil, err
	}
	p.m.targetName = p.plan.Target.Name
	for _, step := range []func(context.Context) error{p.accounts, p.countBooks, p.pages, p.libraries, p.people} {
		if err := step(ctx); err != nil {
			return nil, err
		}
	}
	raw, err := json.Marshal([]any{p.plan, p.seen})
	if err != nil {
		return nil, fmt.Errorf("encoding the plan: %w", err)
	}
	sum := sha256.Sum256(raw)
	p.plan.Revision = hex.EncodeToString(sum[:16])
	return &p.plan, nil
}

// check reads the two libraries, or returns why they cannot be combined.
func check(ctx context.Context, q querier, target, source int) (t, s Library, err error) {
	if target == source {
		return t, s, &Refusal{Reason: RefusedSameLibrary, LibraryID: source}
	}
	for _, library := range []*Library{&t, &s} {
		id := target
		if library == &s {
			id = source
		}
		var kind, language string
		var translate, realtime bool
		err := q.QueryRow(ctx, `
			SELECT id, name, COALESCE(enabled, false), type, book_formats, metadata_language, auto_translate_metadata, realtime_monitoring, poster_path <> '',
			       ARRAY(SELECT path FROM media_folder_paths WHERE media_folder_id = f.id ORDER BY id)
			FROM media_folders f WHERE id = $1`, id).Scan(&library.ID, &library.Name, &library.Enabled, &kind, &library.BookFormats,
			&language, &translate, &realtime, &library.hasPoster, &library.Paths)
		if errors.Is(err, pgx.ErrNoRows) {
			return t, s, catalog.ErrFolderNotFound
		}
		if err != nil {
			return t, s, fmt.Errorf("reading library %d: %w", id, err)
		}
		if kind != librarykind.TypeBooks {
			return t, s, &Refusal{Reason: RefusedNotBooks, LibraryID: id}
		}
		library.settings = map[string]string{
			"metadata_language": language, "auto_translate_metadata": strconv.FormatBool(translate),
			"realtime_monitoring": strconv.FormatBool(realtime),
		}
	}
	for _, a := range t.Paths {
		for _, b := range s.Paths {
			a, b := strings.TrimSuffix(a, "/")+"/", strings.TrimSuffix(b, "/")+"/"
			if strings.HasPrefix(a, b) || strings.HasPrefix(b, a) {
				return t, s, &Refusal{Reason: RefusedOverlap}
			}
		}
	}
	return t, s, checkIdle(ctx, q, target, source)
}

// checkIdle returns a *Refusal when something else changes one of the
// libraries. A scan that waits in the queue is no reason: it waits longer.
func checkIdle(ctx context.Context, q querier, libraries ...int) error {
	for _, id := range libraries {
		var reason *string
		if err := q.QueryRow(ctx, `
			SELECT CASE
				WHEN `+catalog.CombiningSQL("$1::int")+` THEN '`+RefusedCombining+`'
				WHEN EXISTS (SELECT 1 FROM admin_jobs WHERE status IN ('queued', 'running') AND job_type = 'delete_library'
				             AND request_payload->>'library_id' = $1::int::text) THEN '`+RefusedDeleting+`'
				WHEN EXISTS (SELECT 1 FROM admin_jobs WHERE status IN ('queued', 'running') AND job_type = 'library_refresh'
				             AND request_payload->>'library_id' = $1::int::text) THEN '`+RefusedRefreshing+`'
				WHEN EXISTS (SELECT 1 FROM scan_runs WHERE media_folder_id = $1::int
				             AND (status = '`+scanqueue.StatusRunning+`' OR status = '`+scanqueue.StatusAccepted+`' AND trigger = ANY($2))) THEN '`+RefusedScanning+`'
			END`, id, scanqueue.DirectTriggers()).Scan(&reason); err != nil {
			return fmt.Errorf("checking what library %d is doing: %w", id, err)
		}
		if reason != nil {
			return &Refusal{Reason: *reason, LibraryID: id}
		}
	}
	return nil
}

// oneOfSQL is true for a list that has exactly one of the libraries $1 and $2.
func oneOfSQL(list string) string {
	return `(($1::int = ANY(` + list + `)) <> ($2::int = ANY(` + list + `)))`
}

// openInvitationSQL is true for an invitation that someone can still accept.
const openInvitationSQL = `accepted_at IS NULL AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at > now())`

// accounts counts who can see only one of the libraries. The stricter reading
// wins, so they will see neither until an administrator decides.
func (p *planner) accounts(ctx context.Context) error {
	//nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
	rows, err := p.pool.Query(ctx, `
		SELECT '`+AccountsLoseAccess+`', u.id::text, $1 = ANY(COALESCE(u.library_ids, g.library_ids))
		FROM users u LEFT JOIN access_groups g ON g.id = u.access_group_id
		WHERE `+oneOfSQL("COALESCE(u.library_ids, g.library_ids)")+`
		UNION ALL
		SELECT '`+GroupsLoseAccess+`', id::text, $1 = ANY(library_ids) FROM access_groups WHERE `+oneOfSQL("library_ids")+`
		UNION ALL
		SELECT '`+InvitationsLoseAccess+`', id::text, $1 = ANY(library_ids) FROM invitations WHERE `+oneOfSQL("library_ids")+` AND `+openInvitationSQL+`
		ORDER BY 1, 2`, p.m.source, p.m.target)
	if err != nil {
		return fmt.Errorf("reading access lists: %w", err)
	}
	counts := make(map[[2]string]int)
	var kind, id string
	var source bool
	if _, err := pgx.ForEachRow(rows, []any{&kind, &id, &source}, func() error {
		counts[[2]string{kind, side(source)}]++
		p.note(kind+" "+side(source), id)
		return nil
	}); err != nil {
		return fmt.Errorf("reading access lists: %w", err)
	}
	for _, kind := range []string{AccountsLoseAccess, GroupsLoseAccess, InvitationsLoseAccess} {
		for _, library := range []string{LibrarySource, LibraryTarget} {
			p.add(Consequence{Type: kind, Library: library, Count: counts[[2]string{kind, library}]})
		}
	}
	var policies int
	if err := p.pool.QueryRow(ctx, `
		SELECT count(*) FROM policy_documents d JOIN policy_document_versions v ON v.id = d.active_version_id
		WHERE d.enabled AND v.rego_source ILIKE '%librar%' AND v.rego_source ~ ('\m(' || $1::int || '|' || $2::int || ')\M')`,
		p.m.source, p.m.target).Scan(&policies); err != nil {
		return fmt.Errorf("reading access policies: %w", err)
	}
	p.add(Consequence{Type: PoliciesToReview, Count: policies})
	return nil
}

func side(source bool) string {
	if source {
		return LibrarySource
	}
	return LibraryTarget
}

// unlinkedSQL is true for an audiobook or ebook that has no book yet and is
// listed itself.
const unlinkedSQL = `mi.type <> 'book' AND NOT EXISTS (SELECT 1 FROM book_editions be WHERE be.edition_content_id = mi.content_id)`

func (p *planner) countBooks(ctx context.Context) error {
	source, target := &p.plan.Source, &p.plan.Target
	for _, library := range []*Library{source, target} {
		if err := p.pool.QueryRow(ctx, `
			SELECT count(*) FILTER (WHERE mi.type = 'book' OR `+unlinkedSQL+`),
			       count(*) FILTER (WHERE mi.type = 'audiobook'), count(*) FILTER (WHERE mi.type = 'ebook')
			FROM media_item_libraries mil JOIN media_items mi ON mi.content_id = mil.content_id
			WHERE mil.media_folder_id = $1`, library.ID).Scan(&library.Books, &library.Audiobooks, &library.Ebooks); err != nil {
			return fmt.Errorf("counting the books of library %d: %w", library.ID, err)
		}
		//nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
		rows, err := p.pool.Query(ctx, `
			SELECT mi.type, count(*) FROM book_format_hidden_items h JOIN media_items mi ON mi.content_id = h.content_id
			WHERE h.media_folder_id = $1 GROUP BY 1`, library.ID)
		if err != nil {
			return fmt.Errorf("counting the hidden books of library %d: %w", library.ID, err)
		}
		library.hidden = make(map[string]int)
		var format string
		var count int
		if _, err := pgx.ForEachRow(rows, []any{&format, &count}, func() error {
			library.hidden[format] = count
			return nil
		}); err != nil {
			return fmt.Errorf("counting the hidden books of library %d: %w", library.ID, err)
		}
	}
	var both int
	if err := p.pool.QueryRow(ctx, `
		SELECT count(*) FROM media_item_libraries s
		JOIN media_item_libraries t ON t.content_id = s.content_id AND t.media_folder_id = $2
		JOIN media_items mi ON mi.content_id = s.content_id
		WHERE s.media_folder_id = $1 AND (mi.type = 'book' OR `+unlinkedSQL+`)`, source.ID, target.ID).Scan(&both); err != nil {
		return fmt.Errorf("counting the books in both libraries: %w", err)
	}
	p.add(Consequence{Type: BooksInBoth, Count: both})

	switch {
	case source.Enabled && !target.Enabled:
		p.add(Consequence{Type: BooksBecomeHidden, Library: LibrarySource, Reason: ReasonLibraryDisabled, Count: source.Books})
	case target.Enabled && !source.Enabled:
		p.add(Consequence{Type: BooksBecomeVisible, Library: LibrarySource, Reason: ReasonLibraryDisabled, Count: source.Books})
	}
	for _, format := range librarykind.AllFormats() {
		shown := source.shows(format) || target.shows(format)
		if shown {
			p.plan.BookFormats = append(p.plan.BookFormats, format)
		}
		for _, library := range []*Library{source, target} {
			c := Consequence{Type: BooksStayHidden, Library: side(library == source), Format: format, Count: library.hidden[format]}
			if shown && target.Enabled {
				c.Type, c.Reason = BooksBecomeVisible, ReasonFormatOn
			}
			p.add(c)
		}
	}
	return nil
}

func (p *planner) pages(ctx context.Context) error {
	collections, err := p.m.planCollections(ctx, p.pool)
	if err != nil {
		return err
	}
	p.m.collections = collections.twins
	rows, err := p.m.planRows(ctx, p.pool)
	if err != nil {
		return err
	}
	p.m.sections = rows.twins
	p.widened += collections.widened + rows.widened
	for _, c := range []struct {
		kind string
		ids  []string
	}{
		{HomeRowsUpdated, rows.home}, {HomeRowsRemoved, rows.generated},
		{LibraryRowsMoved, rows.moved}, {LibraryRowsRemoved, slices.Sorted(maps.Keys(rows.twins))},
		{CollectionsMoved, collections.moved}, {CollectionsRemoved, slices.Sorted(maps.Keys(collections.twins))},
	} {
		p.add(Consequence{Type: c.kind, Count: len(c.ids)})
		p.note(c.kind, c.ids)
	}
	return nil
}

// libraries compares the settings of the two libraries.
func (p *planner) libraries(ctx context.Context) error {
	source, target := p.plan.Source, p.plan.Target
	for _, format := range p.plan.BookFormats {
		if !source.shows(format) {
			continue
		}
		var differs bool
		if err := p.pool.QueryRow(ctx, `
			SELECT (SELECT jsonb_agg(jsonb_build_array(plugin_installation_id, capability_id, enabled) ORDER BY priority, plugin_installation_id, capability_id)
			        FROM library_provider_chains WHERE media_folder_id = $1 AND content_level = $3)
			   IS DISTINCT FROM
			       (SELECT jsonb_agg(jsonb_build_array(plugin_installation_id, capability_id, enabled) ORDER BY priority, plugin_installation_id, capability_id)
			        FROM library_provider_chains WHERE media_folder_id = $2 AND content_level = $3)`, source.ID, target.ID, format).Scan(&differs); err != nil {
			return fmt.Errorf("comparing metadata providers: %w", err)
		}
		if differs {
			c := Consequence{Type: ProvidersRemoved, Format: format, Count: 1}
			if !target.shows(format) {
				c.Type = ProvidersMoved
			}
			p.add(c)
		}
	}
	var names []string
	for name, value := range source.settings {
		if value != target.settings[name] {
			names = append(names, name)
		}
	}
	if source.hasPoster {
		names = append(names, "poster")
	}
	slices.Sort(names)
	p.add(Consequence{Type: LibrarySettingsRemoved, Count: len(names), Settings: names})
	return nil
}

// people counts what changes for the profiles.
func (p *planner) people(ctx context.Context) error {
	var total profileChanges
	if err := p.eachUser(ctx, p.m, func(ctx context.Context, userID int, store userstore.UserStore) error {
		changes, err := p.m.restrict(ctx, store, false)
		if err != nil {
			return err
		}
		settled, err := p.m.settle(ctx, store, false)
		if err != nil {
			return err
		}
		changes.add(settled)
		if changes != (profileChanges{}) {
			p.note("profiles of", fmt.Sprint(userID, changes))
		}
		total.add(changes)
		return nil
	}); err != nil {
		return err
	}
	p.add(Consequence{Type: ProfilesLoseAccess, Library: LibrarySource, Count: total.loseSource})
	p.add(Consequence{Type: ProfilesLoseAccess, Library: LibraryTarget, Count: total.loseTarget})
	p.add(Consequence{Type: ProfilesHideLibrary, Count: total.hide})
	p.add(Consequence{Type: ProfileSettingsMoved, Count: total.settingsMoved})
	p.add(Consequence{Type: ProfileSettingsRemoved, Count: total.settingsRemoved})
	p.add(Consequence{Type: PersonalCollections, Count: total.collections})
	p.add(Consequence{Type: RulesWidened, Count: p.widened + total.widened})
	return nil
}
