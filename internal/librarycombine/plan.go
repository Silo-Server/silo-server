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
	"time"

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
	// wait is staleAccess.
	wait time.Duration
}

// staleAccess is how long a server may still act on what it read about
// someone's access before a combine began: in a request that was under way, or
// on a socket, which reads it again every 30 seconds at most. No book moves
// before that is over, or someone could see it with rights they no longer have.
const staleAccess = time.Minute

func NewService(pool *pgxpool.Pool, stores userstore.UserStoreProvider, books *bookworks.Service) *Service {
	return &Service{pool: pool, stores: stores, books: books, batch: 100, wait: staleAccess}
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
	// RefusedUserStore: each account has a file of its own
	// (userdb.backend=sqlite), so what profiles may see and chose cannot change
	// in one transaction with the rest. Backups refuse it as well.
	RefusedUserStore  = "sqlite_user_store"
	RefusedOverlap    = "folders_overlap"
	RefusedScanning   = "library_scanning"
	RefusedRefreshing = "library_refreshing"
	RefusedDeleting   = "library_deleting"
	RefusedCombining  = "library_combining"
	RefusedOutdated   = "preview_outdated"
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
// revision covers both, so that a plan for one profile does not stand for
// another.
type planner struct {
	querier
	plan Plan
	m    mapping
	seen []string
}

func (p *planner) add(c Consequence) {
	if c.Count > 0 {
		p.plan.Consequences = append(p.plan.Consequences, c)
	}
}

// addAll adds a consequence for the things with these IDs.
func (p *planner) addAll(kind string, ids []string) {
	p.add(Consequence{Type: kind, Count: len(ids)})
	p.seen = append(append(p.seen, kind), ids...)
}

// Preview returns what combining the source into the target would do. It
// returns a *Refusal, or catalog.ErrFolderNotFound, when they cannot be
// combined.
func (s *Service) Preview(ctx context.Context, target, source int) (*Plan, error) {
	if shared, ok := s.stores.(interface{ StoresAccountsIn(*pgxpool.Pool) bool }); !ok || !shared.StoresAccountsIn(s.pool) {
		return nil, &Refusal{Reason: RefusedUserStore}
	}
	begun, err := interrupted(ctx, s.pool, target, source)
	if begun != nil {
		return &begun.plan, nil
	}
	if err != nil {
		return nil, err
	}
	return makePlan(ctx, s.pool, target, source)
}

func makePlan(ctx context.Context, q querier, target, source int) (_ *Plan, err error) {
	p := &planner{querier: q, plan: Plan{Consequences: []Consequence{}}, m: mapping{source: source, target: target}}
	if p.plan.Target, p.plan.Source, err = check(ctx, q, target, source); err != nil {
		return nil, err
	}
	for _, step := range []func(context.Context) error{p.access, p.countBooks, p.pages, p.libraries} {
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
	return `((` + list + ` @> ARRAY[$1::int]) <> (` + list + ` @> ARRAY[$2::int]))`
}

// limitedToOneSQL selects the profiles whose list has exactly one of them, as a.
const limitedToOneSQL = `user_profile_allowed_libraries a WHERE a.library_id IN ($1::int, $2::int) AND NOT EXISTS (
	SELECT 1 FROM user_profile_allowed_libraries b WHERE b.user_id = a.user_id AND b.profile_id = a.profile_id
	AND b.library_id IN ($1::int, $2::int) AND b.library_id <> a.library_id)`

// hidesOneSQL is true for the setting of a profile that hid exactly one of them
// from itself.
const hidesOneSQL = `key = '` + settingHiddenLibraries + `' AND (value @> to_jsonb($1::int)) <> (value @> to_jsonb($2::int))`

// access counts who can see only one of the libraries. The stricter reading
// wins, so they will see neither until an administrator decides. An invitation
// counts while it can be accepted or sent again.
func (p *planner) access(ctx context.Context) error {
	//nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
	rows, err := p.Query(ctx, `
		SELECT '`+AccountsLoseAccess+`', u.id::text, $1 = ANY(COALESCE(u.library_ids, g.library_ids))
		FROM users u LEFT JOIN access_groups g ON g.id = u.access_group_id
		WHERE `+oneOfSQL("COALESCE(u.library_ids, g.library_ids)")+`
		UNION ALL
		SELECT '`+GroupsLoseAccess+`', id::text, $1 = ANY(library_ids) FROM access_groups WHERE `+oneOfSQL("library_ids")+`
		UNION ALL
		SELECT '`+ProfilesLoseAccess+`', a.user_id || '/' || a.profile_id, a.library_id = $1 FROM `+limitedToOneSQL+`
		  AND EXISTS (SELECT 1 FROM user_profiles p WHERE p.user_id = a.user_id AND p.id = a.profile_id AND p.library_restrictions_enabled)
		UNION ALL
		SELECT '`+InvitationsLoseAccess+`', id::text, $1 = ANY(library_ids) FROM invitations
		WHERE `+oneOfSQL("library_ids")+` AND accepted_at IS NULL AND revoked_at IS NULL
		UNION ALL
		SELECT '`+ProfilesHideLibrary+`', user_id || '/' || profile_id, value @> to_jsonb($1::int) FROM user_setting_values WHERE `+hidesOneSQL+`
		ORDER BY 1, 3 DESC, 2`, p.m.source, p.m.target)
	if err != nil {
		return fmt.Errorf("reading access lists: %w", err)
	}
	var kind, id string
	var source bool
	if _, err := pgx.ForEachRow(rows, []any{&kind, &id, &source}, func() error {
		c := Consequence{Type: kind, Library: side(source)}
		if last := len(p.plan.Consequences) - 1; last >= 0 && p.plan.Consequences[last].Type == c.Type && p.plan.Consequences[last].Library == c.Library {
			p.plan.Consequences[last].Count++
		} else {
			c.Count = 1
			p.plan.Consequences = append(p.plan.Consequences, c)
		}
		p.seen = append(p.seen, kind, c.Library, id)
		return nil
	}); err != nil {
		return fmt.Errorf("reading access lists: %w", err)
	}
	var policies int
	if err := p.QueryRow(ctx, `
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

// listedSQL is true for what a library lists as a book: a book, or an audiobook
// or ebook that has none yet. It goes with a left join of book_editions as be.
const listedSQL = `(mi.type = 'book' OR be.edition_content_id IS NULL)`

func (p *planner) countBooks(ctx context.Context) error {
	source, target := &p.plan.Source, &p.plan.Target
	//nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
	rows, err := p.Query(ctx, `
		SELECT held.media_folder_id = $1, held.hidden, mi.type, count(*), count(*) FILTER (WHERE `+listedSQL+`),
		       bit_xor(hashtextextended(held.content_id, 0))
		FROM (SELECT content_id, media_folder_id, false AS hidden FROM media_item_libraries
		      UNION ALL SELECT content_id, media_folder_id, true FROM book_format_hidden_items) held
		JOIN media_items mi ON mi.content_id = held.content_id
		LEFT JOIN book_editions be ON be.edition_content_id = held.content_id
		WHERE held.media_folder_id IN ($1, $2) GROUP BY 1, 2, 3`, source.ID, target.ID)
	if err != nil {
		return fmt.Errorf("counting books: %w", err)
	}
	// ids stands for the IDs of the counted books, whatever their order.
	type group struct {
		count int
		ids   int64
	}
	hidden := map[*Library]map[string]group{source: {}, target: {}}
	var ofSource, isHidden bool
	var kind string
	var count, listed int
	var ids, sourceIDs int64
	if _, err := pgx.ForEachRow(rows, []any{&ofSource, &isHidden, &kind, &count, &listed, &ids}, func() error {
		library := target
		if ofSource {
			library = source
		}
		if isHidden {
			hidden[library][kind] = group{count, ids}
			return nil
		}
		if ofSource {
			sourceIDs ^= ids
		}
		library.Books += listed
		switch kind {
		case librarykind.FormatAudiobook:
			library.Audiobooks = count
		case librarykind.FormatEbook:
			library.Ebooks = count
		}
		return nil
	}); err != nil {
		return fmt.Errorf("counting books: %w", err)
	}
	var both int
	if err := p.QueryRow(ctx, `
		SELECT count(*) FROM media_item_libraries s
		JOIN media_item_libraries t ON t.content_id = s.content_id AND t.media_folder_id = $2
		JOIN media_items mi ON mi.content_id = s.content_id
		LEFT JOIN book_editions be ON be.edition_content_id = s.content_id
		WHERE s.media_folder_id = $1 AND `+listedSQL, source.ID, target.ID).Scan(&both); err != nil {
		return fmt.Errorf("counting the books in both libraries: %w", err)
	}
	p.add(Consequence{Type: BooksInBoth, Count: both})

	switch {
	case source.Enabled && !target.Enabled:
		p.add(Consequence{Type: BooksBecomeHidden, Library: LibrarySource, Reason: ReasonLibraryDisabled, Count: source.Books})
	case target.Enabled && !source.Enabled:
		p.add(Consequence{Type: BooksBecomeVisible, Library: LibrarySource, Reason: ReasonLibraryDisabled, Count: source.Books})
		p.seen = append(p.seen, fmt.Sprint(sourceIDs))
	}
	for _, format := range librarykind.AllFormats() {
		shown := source.shows(format) || target.shows(format)
		if shown {
			p.plan.BookFormats = append(p.plan.BookFormats, format)
		}
		for _, library := range []*Library{source, target} {
			c := Consequence{Type: BooksStayHidden, Library: side(library == source), Format: format, Count: hidden[library][format].count}
			switch {
			case shown && target.Enabled:
				c.Type, c.Reason = BooksBecomeVisible, ReasonFormatOn
				p.seen = append(p.seen, fmt.Sprint(hidden[library][format].ids))
			case shown:
				c.Reason = ReasonLibraryDisabled
			}
			p.add(c)
		}
	}
	return nil
}

// pages counts what changes on pages, in collections and in what profiles chose.
func (p *planner) pages(ctx context.Context) error {
	collections, err := p.m.planCollections(ctx, p)
	if err != nil {
		return err
	}
	p.m.collections = collections.twins
	rows, err := p.m.planRows(ctx, p)
	if err != nil {
		return err
	}
	p.m.sections = rows.twins
	collectionsOfPeople, widened, err := p.m.personalCollections(ctx, p, p.m.concerned())
	if err != nil {
		return err
	}
	var personal []string
	for _, c := range collectionsOfPeople {
		personal = append(personal, fmt.Sprintf("%d/%s", c.User, c.ID))
	}
	moved, removed, err := p.m.countChoices(ctx, p)
	if err != nil {
		return err
	}
	p.addAll(HomeRowsUpdated, rows.home)
	p.addAll(HomeRowsRemoved, rows.generated)
	p.addAll(LibraryRowsMoved, rows.moved)
	p.addAll(LibraryRowsRemoved, slices.Sorted(maps.Keys(rows.twins)))
	p.addAll(CollectionsMoved, collections.moved)
	p.addAll(CollectionsRemoved, slices.Sorted(maps.Keys(collections.twins)))
	p.addAll(PersonalCollections, personal)
	p.add(Consequence{Type: RulesWidened, Count: collections.widened + rows.widened + widened})
	p.add(Consequence{Type: ProfileSettingsMoved, Count: moved})
	p.add(Consequence{Type: ProfileSettingsRemoved, Count: removed})
	return nil
}

// effectiveChainSQL selects the metadata providers that a library uses for a
// format, as c. A library without a chain for the format uses its old one for
// everything (metadata.ChainRepository.GetChain).
func effectiveChainSQL(library, format string) string {
	return `library_provider_chains c WHERE c.media_folder_id = ` + library + ` AND c.content_level = CASE
		WHEN EXISTS (SELECT 1 FROM library_provider_chains own WHERE own.media_folder_id = ` + library + ` AND own.content_level = ` + format + `)
		THEN ` + format + ` ELSE '' END`
}

// libraries compares the settings of the two libraries.
func (p *planner) libraries(ctx context.Context) error {
	source, target := p.plan.Source, p.plan.Target
	const providers = `(SELECT jsonb_agg(jsonb_build_array(c.plugin_installation_id, c.capability_id, c.enabled) ORDER BY c.priority, c.plugin_installation_id, c.capability_id) FROM `
	for _, format := range p.plan.BookFormats {
		if !source.shows(format) {
			continue
		}
		var differs bool
		if err := p.QueryRow(ctx, `SELECT `+providers+effectiveChainSQL("$1", "$3::text")+`) IS DISTINCT FROM `+providers+effectiveChainSQL("$2", "$3::text")+`)`,
			source.ID, target.ID, format).Scan(&differs); err != nil {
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
