package librarycombine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/bookworks"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/internal/scanqueue"
	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// pair is two books libraries on disk and in the database.
type pair struct {
	t              *testing.T
	pool           *pgxpool.Pool
	service        *Service
	stores         userstore.UserStoreProvider
	tag            string
	target, source int
	// probes is a file that grows with every audio file that is read.
	probes  string
	scanner *scanner.Scanner
}

func newPair(t *testing.T) *pair {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	dir := t.TempDir()
	p := &pair{t: t, pool: pool, tag: "combine-" + uuid.NewString()[:8], probes: filepath.Join(dir, "probes")}
	p.use(pgstore.NewPostgresProvider(pool))
	probe := filepath.Join(dir, "ffprobe")
	if err := os.WriteFile(probe, []byte("#!/bin/sh\necho read >> "+p.probes+`
echo '{"format":{"format_name":"mp3","duration":"60.0","size":"1","bit_rate":"64000","tags":{"artist":"Ada Marsh"}},"streams":[{"index":0,"codec_type":"audio","codec_name":"mp3","channels":2}],"chapters":[]}'
`), 0o755); err != nil {
		t.Fatal(err)
	}
	p.scanner = scanner.NewScanner(scanner.NewFileRepository(pool), probe, nil, 1, true, 24*time.Hour)
	p.target, p.source = p.library(dir, "Listening"), p.library(dir, "Reading")
	t.Cleanup(func() {
		ctx := context.Background()
		// After a failed test, the libraries may still be guarded.
		_, _ = pool.Exec(ctx, `UPDATE library_combines SET finished_at = now() WHERE target_library_id = $1`, p.target)
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id IN (SELECT content_id FROM media_files WHERE file_path LIKE $1)
			OR content_id IN (SELECT work_content_id FROM book_editions WHERE edition_content_id IN (SELECT content_id FROM media_files WHERE file_path LIKE $1))`, dir+"%")
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE name LIKE $1`, p.tag+"%")
		_, _ = pool.Exec(ctx, `DELETE FROM library_collections WHERE title = $1`, p.tag)
		_, _ = pool.Exec(ctx, `DELETE FROM page_sections WHERE title = $1`, p.tag)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE username LIKE $1`, p.tag+"%")
		_, _ = pool.Exec(ctx, `DELETE FROM access_groups WHERE name LIKE $1`, p.tag+"%")
	})
	return p
}

func (p *pair) use(stores userstore.UserStoreProvider) {
	p.stores = stores
	p.service = NewService(p.pool, stores, bookworks.NewService(p.pool))
	p.service.batch, p.service.wait = 1, 0
}

func (p *pair) library(dir, name string) int {
	p.t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(path, 0o755); err != nil {
		p.t.Fatal(err)
	}
	id := scan[int](p, `INSERT INTO media_folders (type, name, enabled) VALUES ('books', $1, true) RETURNING id`, p.tag+" "+name)
	p.exec(`INSERT INTO media_folder_paths (media_folder_id, path) VALUES ($1, $2)`, id, path)
	return id
}

func (p *pair) exec(sql string, args ...any) {
	p.t.Helper()
	if _, err := p.pool.Exec(p.t.Context(), sql, args...); err != nil {
		p.t.Fatalf("%s: %v", sql, err)
	}
}

func scan[T any](p *pair, sql string, args ...any) (v T) {
	p.t.Helper()
	if err := p.pool.QueryRow(p.t.Context(), sql, args...).Scan(&v); err != nil {
		p.t.Fatalf("%s: %v", sql, err)
	}
	return v
}

func (p *pair) want(what string, want any, sql string, args ...any) {
	p.t.Helper()
	got := scan[string](p, `SELECT COALESCE((`+sql+`)::text, '')`, args...)
	if got != fmt.Sprint(want) {
		p.t.Errorf("%s: %s, want %v", what, got, want)
	}
}

func (p *pair) path(library int, name string) string {
	p.t.Helper()
	return filepath.Join(scan[string](p, `SELECT path FROM media_folder_paths WHERE media_folder_id = $1`, library), name)
}

// book writes a file into a library and returns its path.
func (p *pair) book(library int, name string) string {
	p.t.Helper()
	path := p.path(library, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		p.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("%PDF-1.4\n"+name), 0o600); err != nil {
		p.t.Fatal(err)
	}
	return path
}

func (p *pair) scan(library int) *scanner.ScanResult {
	p.t.Helper()
	folder, err := catalog.NewFolderRepository(p.pool).GetByID(p.t.Context(), library)
	if err != nil {
		p.t.Fatal(err)
	}
	result, err := p.scanner.ScanFolder(p.t.Context(), folder)
	if err != nil {
		p.t.Fatal(err)
	}
	return result
}

func (p *pair) item(path string) string {
	p.t.Helper()
	return scan[string](p, `SELECT content_id FROM media_files WHERE file_path = $1`, path)
}

func (p *pair) user(name, libraries string) (id int) {
	p.t.Helper()
	return scan[int](p, `INSERT INTO users (username, email, password_hash, role, library_ids) VALUES ($1::text, $1::text || '@example.com', '', 'user', $2::int[]) RETURNING id`,
		p.tag+name, libraries)
}

func (p *pair) begin(revision func(*Plan)) int64 {
	p.t.Helper()
	plan, err := p.service.Preview(p.t.Context(), p.target, p.source)
	if err != nil {
		p.t.Fatal(err)
	}
	if revision != nil {
		revision(plan)
	}
	id, err := p.start(plan)
	if err != nil {
		p.t.Fatal(err)
	}
	return id
}

func (p *pair) start(plan *Plan) (id int64, err error) {
	err = Retrying(p.t.Context(), func() error {
		return pgx.BeginFunc(p.t.Context(), p.pool, func(tx pgx.Tx) (err error) {
			id, err = p.service.Begin(p.t.Context(), tx, plan, 0)
			return err
		})
	})
	return id, err
}

// finish runs the combine, and stops it a little later each time, as a server
// that restarts would.
func (p *pair) finish(id int64) (stops int) {
	p.t.Helper()
	for {
		ctx, stop := context.WithCancel(p.t.Context())
		reports := 0
		_, err := p.service.Run(ctx, id, func(int, int, string) {
			if reports++; reports > stops/2 {
				stop()
			}
		})
		stop()
		if err == nil {
			return stops
		}
		if !errors.Is(err, context.Canceled) {
			p.t.Fatal(err)
		}
		stops++
	}
}

// Two scanned libraries become one. The preview says what will change, the
// job is stopped again and again, and at the end the next scan has nothing to
// read.
func TestCombineLibrariesDB(t *testing.T) {
	p := newPair(t)
	heard := p.book(p.target, "Ada Marsh/The Long Road/The Long Road.mp3")
	read := p.book(p.target, "Ben Ford/Lanterns/Lanterns.pdf")
	tale := p.book(p.source, "Ada Marsh/A Walker's Tale/A Walker's Tale.pdf")
	map1 := p.book(p.source, "Cleo Hart/Maps/Maps.pdf")
	lost := p.book(p.source, "Cleo Hart/Tides/Tides.pdf")
	if err := os.WriteFile(filepath.Join(filepath.Dir(tale), "metadata.opf"), []byte(`<package xmlns="http://www.idpf.org/2007/opf" version="2.0">
		<metadata xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>A Walker's Tale</dc:title><dc:creator>Ada Marsh</dc:creator></metadata></package>`), 0o600); err != nil {
		t.Fatal(err)
	}
	p.scan(p.target)
	p.scan(p.source)
	if _, err := catalog.NewFolderRepository(p.pool).Update(t.Context(), p.target, catalog.UpdateFolderInput{BookFormats: &[]string{"audiobook"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.NewFolderRepository(p.pool).Update(t.Context(), p.source, catalog.UpdateFolderInput{BookFormats: &[]string{"ebook"}}); err != nil {
		t.Fatal(err)
	}
	// One book is in both, added first in the target. One lost its file.
	both, gone := p.item(map1), p.item(lost)
	p.exec(`UPDATE media_folders SET book_formats = '{audiobook,ebook}' WHERE id = $1`, p.target)
	p.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at) VALUES ($1, $2, '2020-01-02')`, both, p.target)
	p.exec(`UPDATE media_folders SET book_formats = '{audiobook}' WHERE id = $1`, p.target)
	if err := os.Remove(lost); err != nil {
		t.Fatal(err)
	}
	p.scan(p.source)
	p.exec(`DELETE FROM media_item_libraries WHERE content_id = $1`, gone)
	p.exec(`UPDATE media_files SET held_item_first_seen_at = '2019-05-06' WHERE file_path = $1`, lost)
	missingSince := scan[time.Time](p, `SELECT missing_since FROM media_files WHERE file_path = $1`, lost)

	// The source announced its books, and one of them is waiting to be.
	p.exec(`INSERT INTO notification_content_seed_state (library_id, kind) VALUES ($1, 'ebook'), ($2, 'audiobook')`, p.source, p.target)
	p.exec(`INSERT INTO item_availability (library_id, item_id, kind, available_at) VALUES ($1, $2, 'ebook', '2021-01-01'), ($3, $4, 'audiobook', '2021-01-01')`,
		p.source, both, p.target, p.item(heard))
	p.exec(`INSERT INTO release_events (id, library_id, kind, item_id, available_at, dedupe_key) VALUES ($1, $2, 'ebook', $3, now(), $1)`, p.tag, p.source, p.item(tale))

	// Who sees what. A list with one of the two loses it.
	group := scan[int](p, `INSERT INTO access_groups (name, library_ids) VALUES ($1, ARRAY[$2::int]) RETURNING id`, p.tag, p.source)
	onlySource, onlyTarget := p.user("reader", fmt.Sprintf("{%d}", p.source)), p.user("listener", fmt.Sprintf("{%d}", p.target))
	seesBoth := p.user("both", fmt.Sprintf("{%d,%d}", p.target, p.source))
	member := scan[int](p, `INSERT INTO users (username, email, password_hash, role, access_group_id) VALUES ($1::text, $1::text || '@example.com', '', 'user', $2) RETURNING id`, p.tag+"member", group)

	// It could be sent again.
	invitation := scan[int](p, `INSERT INTO invitations (email, token_hash, role, library_ids, created_at, expires_at, delivery, invited_by)
		VALUES ($1::text || '@example.com', $1::text, 'user', ARRAY[$2::int], now() - interval '2 days', now() - interval '1 day', 'link', $3) RETURNING id`, p.tag, p.target, member)

	// The source still has one chain for everything, as older servers wrote it.
	p.exec(`INSERT INTO library_provider_chains (media_folder_id, plugin_installation_id, capability_id, capability_type, content_level, priority, enabled)
		SELECT $1, id, 'old', 'metadata_provider.v1', '', 1, true FROM plugin_installations ORDER BY id LIMIT 1`, p.source)

	// Pages, collections, scans.
	config := func(v string) string {
		return strings.NewReplacer("S", fmt.Sprint(p.source), "T", fmt.Sprint(p.target)).Replace(v)
	}
	row := func(id, scope string, library any, kind, definition string) {
		p.exec(`INSERT INTO page_sections (id, scope, library_id, position, section_type, title, featured, item_limit, config)
			VALUES ($1, $2, $3, (SELECT COALESCE(max(position), -1) + 1 FROM page_sections WHERE scope = $2 AND library_id IS NOT DISTINCT FROM $3::bigint), $4, $5, false, 20, $6)`,
			p.tag+id, scope, library, kind, p.tag, config(definition))
	}
	row("-made", "home", nil, "recently_added", `{"filter_library_id":S,"generated_source":"home_library_recent"}`)
	row("-home", "home", nil, "custom_filter", `{"library_ids":[S],"match":"all"}`)
	row("-posters", "home", nil, "collection_posters", `{"collections":[{"library_collection_id":"`+p.tag+`-kept-s"},{"library_collection_id":"`+p.tag+`-kept-t"},{"library_collection_id":"`+p.tag+`-mine"}]}`)
	row("-own", "library", p.target, "recently_added", `{}`)
	row("-same", "library", p.source, "recently_added", `{}`)
	row("-more", "library", p.source, "custom_filter", `{"library_ids":[S,T]}`)
	collection := func(id, slug, kind, mode, key, query string, library int) {
		p.exec(`INSERT INTO library_collections (id, library_id, slug, title, collection_type, management_mode, management_key, query_definition)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, p.tag+id, library, slug, p.tag, kind, mode, config(key), config(query))
		p.exec(`INSERT INTO library_collection_libraries (collection_id, library_id) VALUES ($1, $2)`, p.tag+id, library)
	}
	collection("-mine", "shelf", "smart", "manual", "", `{"library_ids":[S]}`, p.source)
	collection("-theirs", "shelf", "manual", "manual", "", `{}`, p.target)
	collection("-kept-s", "kept", "manual", "section", p.tag+":library:S", `{}`, p.source)
	collection("-kept-t", "kept", "manual", "section", p.tag+":library:T", `{}`, p.target)

	if problem := func() error {
		_, err := p.service.Preview(t.Context(), p.target, p.target)
		return err
	}(); !reflect.DeepEqual(problem, &Refusal{Reason: RefusedSameLibrary, LibraryID: p.target}) {
		t.Errorf("a library with itself: %v", problem)
	}
	if _, err := p.start(&Plan{Target: Library{ID: p.target}, Source: Library{ID: p.source}, Revision: "old"}); !reflect.DeepEqual(err, &Refusal{Reason: RefusedOutdated}) {
		t.Errorf("starting with another plan than the present one: %v", err)
	}
	// Someone pinned a row and a collection that both libraries have, and hid that row.
	store, err := p.stores.ForUser(t.Context(), seesBoth)
	if err != nil {
		t.Fatal(err)
	}
	profile := uuid.NewString()
	shortcuts := userstore.SettingIdentity{Key: settingShortcuts, Scope: settingscontract.ScopeProfile, ProfileID: profile}
	pins := config(`{"items":[{"type":"section","library_id":S,"section_id":"` + p.tag + `-same","label":"Row"},{"type":"collection","collection_id":"` + p.tag + `-kept-s","label":"Kept"}]}`)
	err = errors.Join(store.CreateProfile(t.Context(), userstore.Profile{ID: profile, Name: "First", IsPrimary: true}),
		store.SaveSectionOverrides(t.Context(), profile, "library", fmt.Sprint(p.source), nil, []userstore.SectionOverride{
			{ID: "o", ProfileID: profile, Scope: "library", LibraryID: fmt.Sprint(p.source), SectionID: p.tag + "-same", Hidden: true}}))
	if err == nil {
		_, err = store.UpsertSettingValue(t.Context(), shortcuts, json.RawMessage(pins))
	}
	if err != nil {
		t.Fatal(err)
	}

	// The same number of hidden books would appear, but another one.
	hide := func(book string) string {
		p.exec(`UPDATE book_format_hidden_items SET content_id = $2 WHERE media_folder_id = $1`, p.target, book)
		plan, err := p.service.Preview(t.Context(), p.target, p.source)
		if err != nil {
			t.Fatal(err)
		}
		return plan.Revision
	}
	if hide(p.item(tale)) == hide(p.item(read)) {
		t.Error("a preview for another hidden book has the same revision")
	}
	var revision string
	id := p.begin(func(plan *Plan) {
		revision = plan.Revision
		want := []Consequence{
			{Type: AccountsLoseAccess, Library: LibrarySource, Count: 2},
			{Type: AccountsLoseAccess, Library: LibraryTarget, Count: 1},
			{Type: GroupsLoseAccess, Library: LibrarySource, Count: 1},
			{Type: InvitationsLoseAccess, Library: LibraryTarget, Count: 1},
			{Type: BooksBecomeVisible, Library: LibraryTarget, Format: "ebook", Reason: ReasonFormatOn, Count: 1},
			{Type: BooksInBoth, Count: 1},
			{Type: HomeRowsUpdated, Count: 2}, {Type: HomeRowsRemoved, Count: 1},
			{Type: LibraryRowsMoved, Count: 1}, {Type: LibraryRowsRemoved, Count: 1},
			{Type: CollectionsMoved, Count: 1}, {Type: CollectionsRemoved, Count: 1},
			{Type: RulesWidened, Count: 2}, {Type: ProfileSettingsMoved, Count: 1}, {Type: ProvidersMoved, Format: "ebook", Count: 1},
		}
		got := slices.DeleteFunc(slices.Clone(plan.Consequences), func(c Consequence) bool { return c.Type == PoliciesToReview })
		slices.SortStableFunc(got, byType)
		slices.SortStableFunc(want, byType)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("the preview says\n%+v\nwant\n%+v", got, want)
		}
		if plan.Target.Books != 2 || plan.Source.Books != 2 || !slices.Equal(plan.BookFormats, []string{"audiobook", "ebook"}) {
			t.Errorf("the preview counts %+v and %+v, with %v", plan.Target, plan.Source, plan.BookFormats)
		}
	})

	// While it runs, a scan is accepted, but no worker takes it.
	queue := scanqueue.NewRepository(p.pool)
	if _, _, err := queue.Create(t.Context(), scanqueue.CreateInput{LibraryID: p.source, Mode: scanqueue.ModeLibrary, Trigger: "schedule"}); err != nil {
		t.Fatal(err)
	}
	// While it runs, nothing scans either library, and the plan it began with
	// is the one that goes on.
	if _, _, err := queue.Create(t.Context(), scanqueue.CreateInput{LibraryID: p.target, Mode: scanqueue.ModeSubtree, Path: "/x", Trigger: scanqueue.TriggerAdminItemRefresh}); !errors.Is(err, catalog.ErrLibraryCombining) {
		t.Errorf("a refresh scans a library that is being combined: %v", err)
	}
	// One that was accepted just before.
	p.exec(`INSERT INTO scan_runs (id, media_folder_id, mode, path, trigger, status) VALUES ($1, $2, 'subtree', '/x', 'admin_item_refresh', 'accepted')`, p.tag, p.target)
	if _, err := queue.Start(t.Context(), p.tag); !errors.Is(err, scanqueue.ErrScanRunNotFound) {
		t.Errorf("a scan started in a library that is being combined: %v", err)
	}
	p.exec(`DELETE FROM scan_runs WHERE id = $1`, p.tag)
	run, err := queue.ClaimNextAccepted(t.Context(), 1000, 1000)
	if err != nil || run != nil && run.MediaFolderID == p.source {
		t.Errorf("a worker claimed %+v, %v", run, err)
	} else if run != nil {
		p.exec(`UPDATE scan_runs SET status = 'accepted', started_at = NULL, heartbeat_at = NULL WHERE id = $1`, run.ID) // another test's
	}
	if _, err := p.pool.Exec(t.Context(), `DELETE FROM library_provider_chains WHERE media_folder_id = $1`, p.source); !catalog.IsLibraryCombining(err) {
		t.Errorf("replacing the providers of a library that is being combined: %v", err)
	}
	// Every start of the server does this.
	p.exec(`INSERT INTO library_provider_chains (media_folder_id, plugin_installation_id, capability_id, capability_type, content_level, priority, enabled)
		SELECT $1, id, 'new', 'metadata_provider.v1', 'audiobook', 1, true FROM plugin_installations ORDER BY id LIMIT 1`, p.target)
	if unfinished, err := p.service.Unfinished(t.Context()); err != nil || !slices.Contains(unfinished, Unfinished{Target: p.target, Source: p.source, Interrupted: true}) {
		t.Errorf("an administrator cannot see the combine that has no job: %+v, %v", unfinished, err)
	}
	if again, err := p.service.Preview(t.Context(), p.target, p.source); err != nil || !again.Interrupted || again.Revision != revision {
		t.Errorf("the combine cannot go on with its preview: %+v, %v", again, err)
	}
	files := scan[string](p, `SELECT string_agg(id || ' ' || file_path || ' ' || COALESCE(content_id, ''), E'\n' ORDER BY id) FROM media_files WHERE media_folder_id IN ($1, $2)`, p.source, p.target)
	if stops := p.finish(id); stops < 5 {
		t.Errorf("the job was stopped only %d times", stops)
	}
	if _, err := p.service.Preview(t.Context(), p.target, p.source); !errors.Is(err, catalog.ErrFolderNotFound) {
		t.Errorf("combining them once more: %v", err)
	}

	p.want("the source", 0, `SELECT count(*) FROM media_folders WHERE id = $1`, p.source)
	p.want("the target", "{audiobook,ebook} 2", `SELECT book_formats::text || ' ' || (SELECT count(*) FROM media_folder_paths WHERE media_folder_id = f.id) FROM media_folders f WHERE id = $1`, p.target)
	p.want("the files", files, `SELECT string_agg(id || ' ' || file_path || ' ' || COALESCE(content_id, ''), E'\n' ORDER BY id) FROM media_files WHERE media_folder_id = $1`, p.target)
	p.want("the added date of a book in both", "2020-01-02", `SELECT first_seen_at::date FROM media_item_libraries WHERE content_id = $1`, both)
	p.want("the hidden book", 1, `SELECT count(*) FROM media_item_libraries WHERE content_id = $1`, p.item(read))
	p.want("the missing file", true, `SELECT missing_since = $2 AND held_item_first_seen_at = '2019-05-06' FROM media_files WHERE file_path = $1`, lost, missingSince)
	p.want("books that a scan would announce", 0, `SELECT count(*) FROM media_item_libraries mil JOIN media_items mi USING (content_id)
		WHERE media_folder_id = $1 AND mi.type <> 'book' AND NOT EXISTS (SELECT 1 FROM item_availability a WHERE a.library_id = $1 AND a.item_id = content_id AND a.kind = mi.type)`, p.target)
	p.want("announcing formats", "audiobook,ebook", `SELECT string_agg(kind, ',' ORDER BY kind) FROM notification_content_seed_state WHERE library_id = $1`, p.target)
	p.want("the waiting announcement", p.target, `SELECT library_id FROM release_events WHERE id = $1`, p.tag)

	p.want("the access lists", fmt.Sprintf("%d {}\n%d {}\n%d {%d}\n%d group", onlySource, onlyTarget, seesBoth, p.target, member),
		`SELECT string_agg(id || ' ' || COALESCE(library_ids::text, 'group'), E'\n' ORDER BY id) FROM users WHERE username LIKE $1`, p.tag+"%")
	p.want("the expired invitation", "{}", `SELECT library_ids FROM invitations WHERE id = $1`, invitation)
	p.want("the providers", "audiobook new, ebook old", `SELECT string_agg(content_level || ' ' || capability_id, ', ' ORDER BY content_level) FROM library_provider_chains WHERE media_folder_id = $1`, p.target)
	p.want("the group", "{}", `SELECT library_ids FROM access_groups WHERE id = $1`, group)
	p.want("sessions that must be checked again", 3, `SELECT count(*) FROM users WHERE username LIKE $1 AND access_policy_revision > 1`, p.tag+"%")

	p.want("the rows", config(`-home home {"match": "all", "library_ids": [T]}
-more T {"library_ids": [T]}
-own T {}
-posters home {"collections": [{"library_collection_id": "-kept-t"}, {"library_collection_id": "-mine"}]}`), `SELECT string_agg(replace(id, $1, '') || ' ' || COALESCE(library_id::text, 'home') || ' ' || replace(config::text, $1, ''), E'\n' ORDER BY id) FROM page_sections WHERE title = $1`, p.tag)
	p.want("the collections", config(`-kept-t kept {T}
-mine shelf-2 {T}
-theirs shelf {T}`), `SELECT string_agg(replace(id, $1, '') || ' ' || slug || ' ' || (SELECT array_agg(library_id)::text FROM library_collection_libraries WHERE collection_id = c.id), E'\n' ORDER BY id)
		FROM library_collections c WHERE title = $1`, p.tag)
	p.want("the rule of a collection", config(`{"library_ids": [T]}`), `SELECT query_definition FROM library_collections WHERE id = $1`, p.tag+"-mine")
	pinned, err := store.GetSettingValue(t.Context(), shortcuts)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.ReplaceAll(string(encode(decode(pinned.Value))), p.tag, ""), config(`{"items":[{"label":"Row","library_id":T,"section_id":"-own","type":"section"},{"collection_id":"-kept-t","label":"Kept","type":"collection"}]}`); got != want {
		t.Errorf("the pins are %s, want %s", got, want)
	}
	if page, err := store.ListSectionOverrides(t.Context(), profile, "library", fmt.Sprint(p.target)); err != nil || len(page) != 1 || page[0].SectionID != p.tag+"-own" || !page[0].Hidden {
		t.Errorf("the hidden row became %+v, %v", page, err)
	}
	p.want("the waiting scan", "accepted", `SELECT string_agg(status, ',') FROM scan_runs WHERE media_folder_id = $1`, p.target)

	before, err := os.ReadFile(p.probes)
	if err != nil {
		t.Fatal(err)
	}
	result := p.scan(p.target)
	after, err := os.ReadFile(p.probes)
	if err != nil {
		t.Fatal(err)
	}
	if result.Unchanged != 4 || result.New+result.Updated+result.Missing+result.FilesDeleted+result.ItemsDeleted+result.Errors != 0 || len(before) != len(after) {
		t.Errorf("the next scan = %+v and read %d audio files, want 4 unchanged and none read", result, strings.Count(string(after[len(before):]), "read"))
	}
}

func byType(a, b Consequence) int {
	return strings.Compare(a.Type+a.Library, b.Type+b.Library)
}

// What profiles chose moves, and a profile that saw only one of the libraries
// sees neither. A server that keeps this in files refuses.
func TestCombineProfilesDB(t *testing.T) {
	p := newPair(t)
	ctx := t.Context()
	store, err := p.stores.ForUser(ctx, scan[int](p, `INSERT INTO users (username, email, password_hash, role) VALUES ($1::text, $1::text || '@example.com', '', 'user') RETURNING id`, p.tag))
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ids := map[string]string{}
	for name, libraries := range map[string][]int{"all": nil, "both": {p.source, p.target}, "reader": {p.source}, "listener": {p.target}} {
		ids[name] = uuid.NewString()
		must(store.CreateProfile(ctx, userstore.Profile{ID: ids[name], Name: name, IsPrimary: name == "all", LibraryRestrictionsEnabled: libraries != nil, AllowedLibraryIDs: libraries}))
	}
	all := ids["all"]
	config := func(v string) string {
		return strings.NewReplacer("S", fmt.Sprint(p.source), "T", fmt.Sprint(p.target)).Replace(v)
	}
	set := func(key string, scope settingscontract.Scope, library int, value string) {
		t.Helper()
		_, err := store.UpsertSettingValue(ctx, userstore.SettingIdentity{Key: key, Scope: scope, ProfileID: all, LibraryID: library}, json.RawMessage(config(value)))
		must(err)
	}
	set(settingHiddenLibraries, settingscontract.ScopeProfile, 0, `[S]`)
	set(settingLibraryOrder, settingscontract.ScopeProfile, 0, `[S,T]`)
	set(settingShortcuts, settingscontract.ScopeProfile, 0, `{"items":[{"type":"library","library_id":S,"label":"Reading"},{"type":"section","library_id":S,"section_id":"row","label":"Row"},{"type":"library","library_id":T,"label":"Mine"}]}`)
	set("playback.audio_language", settingscontract.ScopeProfileLibrary, p.source, `"de"`)
	set("playback.subtitle_language", settingscontract.ScopeProfileLibrary, p.source, `"de"`)
	set("playback.subtitle_language", settingscontract.ScopeProfileLibrary, p.target, `"en"`)
	must(store.UpsertLibraryPlaybackPreference(ctx, userstore.LibraryPlaybackPreference{ProfileID: all, LibraryID: p.source, AudioLanguage: "de", HasAudioLanguage: true}))
	place := 3
	must(store.SaveSectionOverrides(ctx, all, "library", fmt.Sprint(p.source), nil, []userstore.SectionOverride{{ID: "o1", ProfileID: all, Scope: "library", LibraryID: fmt.Sprint(p.source), SectionID: "row", Hidden: true, Position: &place}}))
	must(store.SaveSectionOverrides(ctx, all, "home", "", nil, []userstore.SectionOverride{{ID: "o2", ProfileID: all, Scope: "home", IsUserAdded: true, UserSectionType: "custom_filter", UserConfig: config(`{"library_ids":[S]}`)}}))
	made, err := store.CreateCollection(ctx, userstore.CreateCollectionInput{CreatorProfileID: all, Name: "Mine", CollectionType: "smart", QueryDefinition: config(`{"library_ids":[S]}`)})
	must(err)

	// As many profiles lose access when two of them change places, but others.
	first, err := p.service.Preview(ctx, p.target, p.source)
	must(err)
	lists := func(one, both string) {
		must(store.UpdateProfile(ctx, ids[one], userstore.UpdateProfileInput{AllowedLibraryIDs: &[]int{p.target}}))
		must(store.UpdateProfile(ctx, ids[both], userstore.UpdateProfileInput{AllowedLibraryIDs: &[]int{p.source, p.target}}))
	}
	lists("both", "listener")
	second, err := p.service.Preview(ctx, p.target, p.source)
	must(err)
	if first.Revision == second.Revision || !reflect.DeepEqual(first.Consequences, second.Consequences) {
		t.Errorf("a preview for other profiles has the revision %s as well, or other counts: %+v", second.Revision, second.Consequences)
	}
	lists("listener", "both")

	id := p.begin(func(plan *Plan) {
		want := []Consequence{
			{Type: ProfilesHideLibrary, Library: LibrarySource, Count: 1},
			{Type: ProfilesLoseAccess, Library: LibrarySource, Count: 1}, {Type: ProfilesLoseAccess, Library: LibraryTarget, Count: 1},
			{Type: PersonalCollections, Count: 1}, {Type: RulesWidened, Count: 1}, {Type: ProfileSettingsMoved, Count: 3}, {Type: ProfileSettingsRemoved, Count: 1},
		}
		if got := slices.DeleteFunc(slices.Clone(plan.Consequences), func(c Consequence) bool { return c.Type == PoliciesToReview }); !reflect.DeepEqual(got, want) {
			t.Errorf("the preview says\n%+v\nwant\n%+v", got, want)
		}
	})
	p.finish(id)

	for name, want := range map[string][]int{"all": nil, "both": {p.target}, "reader": nil, "listener": nil} {
		profile, err := store.GetProfile(ctx, ids[name])
		must(err)
		if len(profile.AllowedLibraryIDs)+len(want) > 0 && !slices.Equal(profile.AllowedLibraryIDs, want) || profile.LibraryRestrictionsEnabled != (name != "all") {
			t.Errorf("profile %s may see %v (limited: %v), want %v", name, profile.AllowedLibraryIDs, profile.LibraryRestrictionsEnabled, want)
		}
	}
	values, err := store.ListAllSettingValues(ctx)
	must(err)
	var got []string
	for _, v := range values {
		got = append(got, fmt.Sprint(v.Key, " ", v.LibraryID, " ", string(encode(decode(v.Value)))))
	}
	want := strings.Split(config(`nav.shortcuts 0 {"items":[{"label":"`+p.tag+` Listening","library_id":T,"type":"library"},{"label":"Row","library_id":T,"section_id":"row","type":"section"}]}
playback.audio_language T "de"
playback.subtitle_language T "en"
ui.disabled_library_ids 0 [T]
ui.library_order 0 [T]`), "\n")
	if slices.Sort(got); !slices.Equal(got, want) {
		t.Errorf("the settings are\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	playback, err := store.ListLibraryPlaybackPreferences(ctx, all)
	must(err)
	if len(playback) != 1 || playback[0].LibraryID != p.target || playback[0].AudioLanguage != "de" {
		t.Errorf("the playback preferences are %+v", playback)
	}
	page, err := store.ListSectionOverrides(ctx, all, "library", fmt.Sprint(p.target))
	must(err)
	if len(page) != 1 || page[0].SectionID != "row" || !page[0].Hidden || page[0].Position != nil {
		t.Errorf("the changes to the library page are %+v", page)
	}
	home, err := store.ListSectionOverrides(ctx, all, "home", "")
	must(err)
	if len(home) != 1 || home[0].UserConfig != config(`{"library_ids":[T]}`) {
		t.Errorf("the changes to the home page are %+v", home)
	}
	collection, err := store.GetCollection(ctx, made.ID)
	must(err)
	if got := string(encode(decode([]byte(collection.QueryDefinition)))); got != config(`{"library_ids":[T]}`) {
		t.Errorf("the rule of a personal collection is %s", got)
	}

	files := userdb.NewSQLiteProvider(userdb.NewUserDBPool(userdb.PoolConfig{DataDir: t.TempDir()}))
	t.Cleanup(func() { _ = files.Close() })
	if _, err := NewService(p.pool, files, bookworks.NewService(p.pool)).Preview(ctx, p.target, p.source); !reflect.DeepEqual(err, &Refusal{Reason: RefusedUserStore}) {
		t.Errorf("a server with a file for each account: %v", err)
	}
}

// Someone saves a change of the page that stays while the job moves changes to
// it. The save has read the page before the job and writes it after, so without
// a common lock one of the two would be lost.
func TestCombineWaitsForPageSaveDB(t *testing.T) {
	p := newPair(t)
	ctx := t.Context()
	user, profile := p.user("reader", fmt.Sprintf("{%d,%d}", p.source, p.target)), uuid.NewString()
	store, err := p.stores.ForUser(ctx, user)
	if err != nil {
		t.Fatal(err)
	}
	change := func(library int, section string) userstore.SectionOverride {
		return userstore.SectionOverride{ID: section, ProfileID: profile, Scope: "library", LibraryID: fmt.Sprint(library), SectionID: section, Hidden: true}
	}
	if err := errors.Join(store.CreateProfile(ctx, userstore.Profile{ID: profile, Name: "First", IsPrimary: true}),
		store.SaveSectionOverrides(ctx, profile, "library", fmt.Sprint(p.source), nil, []userstore.SectionOverride{change(p.source, "moved")})); err != nil {
		t.Fatal(err)
	}
	id := p.begin(nil)
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := pgstore.LockSectionOverrides(ctx, tx, user); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := p.service.Run(ctx, id, func(int, int, string) {})
		done <- err
	}()
	for waits := false; !waits; {
		if len(done) > 0 {
			t.Fatal("the job ended beside a save")
		}
		waits = scan[bool](p, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1::int = ANY(pg_blocking_pids(pid)))`, int(tx.Conn().PgConn().PID()))
	}
	if _, err := tx.Exec(ctx, `INSERT INTO user_settings (user_id, key, value) VALUES ($1, $2, $3)`,
		user, overridesKey(p.target), string(encode([]userstore.SectionOverride{change(p.target, "saved")}))); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(tx.Commit(ctx), <-done); err != nil {
		t.Fatal(err)
	}
	page, err := store.ListSectionOverrides(ctx, profile, "library", fmt.Sprint(p.target))
	if err != nil || len(page) != 2 {
		t.Errorf("the page has the changes %+v, %v, want the one saved and the one moved", page, err)
	}
}

// Others change access, rows, settings and the libraries themselves all the time
// while the job runs, stops and goes on. At no moment does anyone have exactly
// one of the two libraries. In the end those who were left alone see what the
// preview said, and the others what their last change says.
func TestCombineBesideOtherWritersDB(t *testing.T) {
	p := newPair(t)
	ctx := t.Context()
	for i := range 9 {
		p.book(p.source, fmt.Sprintf("Ada Marsh/Tale %d/Tale %d.pdf", i, i))
	}
	p.scan(p.source)
	other := p.library(t.TempDir(), "Other")
	lists := [][]int{{}, {p.source}, {p.target}, {p.source, p.target}, {other}, {p.source, other}, {p.target, other}, {p.source, p.target, other}}
	type account struct {
		user    int
		store   userstore.UserStore
		profile string
		// want are the lists of the account and the profile as last written.
		account, limited []int
	}
	accounts := make([]*account, 2*len(lists))
	for i := range accounts {
		a := &account{user: p.user(fmt.Sprint(i), "{}"), profile: uuid.NewString(), account: lists[i%len(lists)], limited: lists[(i*3+1)%len(lists)]}
		p.exec(`UPDATE users SET library_ids = $2 WHERE id = $1`, a.user, a.account)
		var err error
		if a.store, err = p.stores.ForUser(ctx, a.user); err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(a.store.CreateProfile(ctx, userstore.Profile{ID: uuid.NewString(), Name: "First", IsPrimary: true}),
			a.store.CreateProfile(ctx, userstore.Profile{ID: a.profile, Name: "Limited", LibraryRestrictionsEnabled: true, AllowedLibraryIDs: a.limited})); err != nil {
			t.Fatal(err)
		}
		accounts[i] = a
	}
	both := func(list []int) bool { return slices.Contains(list, p.source) && slices.Contains(list, p.target) }
	alone, busy := accounts[:len(lists)], accounts[len(lists):]
	var books []string
	for i := range 9 {
		books = append(books, p.item(p.path(p.source, fmt.Sprintf("Ada Marsh/Tale %d/Tale %d.pdf", i, i))))
	}
	resolver := access.NewResolver(auth.NewUserRepository(p.pool), p.stores, nil, access.NewGroupStore(p.pool))
	resolve := func(a *account) (access.Scope, error) {
		return resolver.Resolve(ctx, access.ResolveInput{UserID: a.user, ProfileID: a.profile})
	}
	// A request keeps the access it began with for as long as the job waits.
	p.service.wait = 600 * time.Millisecond
	items := catalog.NewItemRepository(p.pool)
	for i := range 4 {
		p.exec(`INSERT INTO notification_deliveries (id, user_id, profile_id, library_id, type, reason_flags) VALUES ($1::text || $2::int, $3, $4, $5, 'request.test', '{}')`, p.tag, i, busy[0].user, busy[0].profile, p.source)
	}

	running, stop := context.WithCancel(ctx)
	defer stop()
	var writers sync.WaitGroup
	write := func(what string, once func(n int) error) {
		writers.Go(func() {
			for n := 0; running.Err() == nil; n++ {
				if err := once(n); err != nil && running.Err() == nil {
					t.Errorf("%s: %v", what, err)
					return
				}
			}
		})
	}
	for i := range 4 {
		write("reading books in a request that is under way", func(n int) error {
			a := alone[(n*4+i)%len(alone)]
			began := time.Now()
			scope, err := resolve(a)
			if err != nil || both(a.account) && both(a.limited) || slices.Contains(scope.AllowedLibraryIDs, p.source) {
				return err // they may see the books
			}
			filter := catalog.AccessFilter{AllowedLibraryIDs: scope.AllowedLibraryIDs}
			for time.Since(began) < p.service.wait*3/4 {
				for _, id := range books {
					if items.EnsureAccessible(ctx, id, filter) == nil {
						return fmt.Errorf("someone with %v sees a book of the other library", scope.AllowedLibraryIDs)
					}
				}
			}
			return nil
		})
	}
	id := p.begin(nil)
	// saved are the last choices for the source that were made while it existed.
	saved, pages := [2][]int{make([]int, len(busy)), make([]int, len(busy))}, make([]int, len(busy))
	order := func(a *account) userstore.SettingIdentity {
		return userstore.SettingIdentity{Key: settingLibraryOrder, Scope: settingscontract.ScopeProfile, ProfileID: a.profile}
	}
	errGone := errors.New("the library is gone")
	exists := func(q interface {
		QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	}) error {
		var there bool
		err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_folders WHERE id = $1)`, p.source).Scan(&there)
		if err == nil && !there {
			return errGone
		}
		return err
	}
	// Each kind has a writer of its own, or waiting for one would cover the other.
	// The second does not take the lock that preference transactions share.
	hold := func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_sleep(0.03)`); err != nil {
			return err
		}
		return exists(tx)
	}
	for kind, save := range []func(a *account, choice int) error{
		func(a *account, choice int) error {
			return a.store.(userstore.PreferenceSettingsTransactioner).WithPreferenceSettingsTransaction(ctx, func(w userstore.PreferenceSettingsWriter) error {
				if err := w.UpsertLibraryPlaybackPreference(ctx, userstore.LibraryPlaybackPreference{ProfileID: a.profile, LibraryID: p.source, AudioLanguage: fmt.Sprint(choice), HasAudioLanguage: true}); err != nil {
					return err
				}
				return hold(w.(userstore.AuditedProfileWriter).AuditTx())
			})
		},
		func(a *account, choice int) error {
			return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `INSERT INTO user_setting_values (user_id, profile_id, key, scope, value) VALUES ($1, $2, $3, 'profile', $4)
					ON CONFLICT (user_id, profile_id, key) WHERE scope = 'profile' DO UPDATE SET value = EXCLUDED.value`,
					a.user, a.profile, settingLibraryOrder, fmt.Sprintf("[%d,%d,%d]", p.source, other, choice)); err != nil {
					return err
				}
				return hold(tx)
			})
		},
	} {
		write("saving choices for the library that goes", func(n int) error {
			i, choice := n%len(busy), 1_000_000+n
			err := save(busy[i], choice)
			if errors.Is(err, errGone) {
				return nil
			}
			if err == nil {
				saved[kind][i] = choice
			}
			return err
		})
	}
	write("changing the page of the library that goes", func(n int) error {
		if err := exists(p.pool); err != nil {
			return nil //nolint:nilerr // there is no page any more
		}
		i, limit := n%len(busy), n+1
		a, library := busy[i], fmt.Sprint(p.source)
		if err := a.store.SaveSectionOverrides(ctx, a.profile, "library", library, nil, []userstore.SectionOverride{
			{ID: "o", ProfileID: a.profile, Scope: "library", LibraryID: library, SectionID: "row", ItemLimit: &limit}}); err != nil {
			return err
		}
		if exists(p.pool) == nil {
			pages[i] = limit
		}
		return nil
	})
	write("reading notifications", func(int) error {
		_, err := p.pool.Exec(ctx, `UPDATE notification_deliveries SET read_at = clock_timestamp() WHERE user_id = $1`, busy[0].user)
		return err
	})
	write("changing accounts", func(n int) error {
		a := busy[n%len(busy)]
		if err := p.pool.QueryRow(ctx, `UPDATE users SET library_ids = $2 WHERE id = $1 RETURNING library_ids`, a.user, lists[rand.IntN(len(lists))]).Scan(&a.account); err != nil {
			return err
		}
		_, err := p.pool.Exec(ctx, `INSERT INTO invitations (email, token_hash, role, library_ids, expires_at, delivery, invited_by) VALUES ($1::text || '@example.com', $1::text, 'user', $2, now(), 'link', $3)`,
			uuid.NewString(), lists[rand.IntN(len(lists))], a.user)
		return err
	})
	write("changing profiles", func(n int) error {
		a := busy[n%len(busy)]
		list := slices.Clone(lists[rand.IntN(len(lists))])
		err := a.store.UpdateProfile(ctx, a.profile, userstore.UpdateProfileInput{AllowedLibraryIDs: &list})
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "23503" {
			return nil // the source is gone
		}
		if err != nil {
			return err
		}
		now, err := a.store.GetProfile(ctx, a.profile)
		if err == nil {
			a.limited = now.AllowedLibraryIDs
		}
		return err
	})
	write("adding rows", func(n int) error {
		_, err := p.pool.Exec(ctx, `INSERT INTO page_sections (id, scope, position, section_type, title, featured, item_limit, config)
			SELECT $1::text || $2::int, 'home', 900, 'custom_filter', $1, false, 20, jsonb_build_object('library_ids', ARRAY[$3::int])
			WHERE EXISTS (SELECT 1 FROM media_folders WHERE id = $3::int)`, p.tag, n, p.source)
		return err
	})
	write("editing a library", func(n int) error {
		library := []int{p.source, p.target}[n%2]
		// As FolderRepository.Update does: a folder is locked before its library here,
		// and the job locks them the other way round.
		err := catalog.RetryOnDeadlock(ctx, func() error {
			_, err := p.pool.Exec(ctx, []string{
				`UPDATE media_folders SET name = name || 'x' WHERE id = $1`,
				`UPDATE media_folder_paths SET path = path || 'x' WHERE media_folder_id = $1`,
			}[n/2%2], library)
			return err
		})
		var finished bool
		if err == nil {
			err = p.pool.QueryRow(ctx, `SELECT finished_at IS NOT NULL FROM library_combines WHERE id = $1`, id).Scan(&finished)
			if err == nil && !finished {
				return errors.New("it was accepted")
			}
			<-running.Done()
			return err
		}
		if catalog.IsLibraryCombining(err) {
			return nil
		}
		return err
	})
	write("looking for someone with one of the libraries", func(int) error {
		var one int
		err := p.pool.QueryRow(ctx, `
			SELECT count(*) FROM library_combines c, LATERAL (
				SELECT library_ids FROM users UNION ALL SELECT library_ids FROM invitations UNION ALL SELECT library_ids FROM access_groups
				UNION ALL SELECT array_agg(library_id) FROM user_profile_allowed_libraries GROUP BY user_id, profile_id) list
			WHERE c.id = $1 AND c.finished_at IS NULL
			  AND (c.source_library_id = ANY(list.library_ids)) <> (c.target_library_id = ANY(list.library_ids))`, id).Scan(&one)
		if err == nil && one > 0 {
			return fmt.Errorf("%d lists have", one)
		}
		return err
	})
	stops := p.finish(id)
	stop()
	writers.Wait()
	t.Logf("the job was stopped %d times", stops)
	check := func(a *account, target bool) {
		scope, err := resolve(a)
		if err != nil {
			t.Fatal(err)
		}
		var want []int
		if target {
			want = append(want, p.target)
		}
		if slices.Contains(a.account, other) && slices.Contains(a.limited, other) {
			want = append(want, other)
		}
		if got := slices.Sorted(slices.Values(scope.AllowedLibraryIDs)); !scope.LibrariesRestricted || !slices.Equal(got, want) {
			t.Errorf("an account with %v and a profile with %v sees %v, want %v", a.account, a.limited, got, want)
		}
	}
	for _, a := range alone {
		check(a, both(a.account) && both(a.limited))
	}
	for _, a := range busy {
		// Their lists were read back, so they are already as the rule left them.
		check(a, slices.Contains(a.account, p.target) && slices.Contains(a.limited, p.target))
	}
	p.want("rows that name the source", 0, `SELECT count(*) FROM page_sections WHERE title = $1 AND config->'library_ids' @> to_jsonb($2::int)`, p.tag, p.source)
	for i, a := range busy {
		pref, err := a.store.GetLibraryPlaybackPreference(ctx, a.profile, p.target)
		if err != nil {
			t.Fatal(err)
		}
		value, err := a.store.GetSettingValue(ctx, order(a))
		if err != nil {
			t.Fatal(err)
		}
		if saved[0][i] == 0 || pref == nil || pref.AudioLanguage != fmt.Sprint(saved[0][i]) {
			t.Errorf("the language that was saved last, %d, became %+v", saved[0][i], pref)
		}
		if saved[1][i] == 0 || value == nil || string(encode(decode(value.Value))) != fmt.Sprintf("[%d,%d,%d]", p.target, other, saved[1][i]) {
			t.Errorf("the order that was saved last, %d, became %+v", saved[1][i], value)
		}
		page, err := a.store.ListSectionOverrides(ctx, a.profile, "library", fmt.Sprint(p.target))
		if err != nil {
			t.Fatal(err)
		}
		// One save can have ended just as the library went, uncounted.
		if len(page) != 1 || page[0].ItemLimit == nil || *page[0].ItemLimit < pages[i] {
			t.Errorf("the change of the page that was saved last, %d, became %+v", pages[i], page)
		}
	}
	p.want("notifications", 4, `SELECT count(*) FROM notification_deliveries WHERE user_id = $1 AND library_id = $2`, busy[0].user, p.target)
	p.want("choices that name the source", 0, `SELECT (SELECT count(*) FROM user_library_playback_preferences WHERE library_id = $1)
		+ (SELECT count(*) FROM user_setting_values WHERE library_id = $1 OR key = 'ui.library_order' AND value @> to_jsonb($1::int))`, p.source)
	p.want("books in the target", 9, `SELECT count(*) FROM media_item_libraries mil JOIN media_items mi USING (content_id) WHERE media_folder_id = $1 AND mi.type = 'ebook'`, p.target)
}

// Every column that can hold a library's ID has to say what happens to it.
func TestReferencesCoverTheSchemaDB(t *testing.T) {
	p := newPair(t)
	rows, err := p.pool.Query(t.Context(), `
		SELECT c.table_name || '.' || c.column_name FROM information_schema.columns c
		JOIN information_schema.tables t USING (table_schema, table_name)
		WHERE c.table_schema = 'public' AND t.table_type = 'BASE TABLE'
		  AND (c.column_name ~ '(library|folder)_ids?$' OR EXISTS (
			SELECT 1 FROM pg_constraint f JOIN pg_attribute a ON a.attrelid = f.conrelid AND a.attnum = ANY(f.conkey)
			WHERE f.contype = 'f' AND f.confrelid = 'media_folders'::regclass
			  AND f.conrelid = to_regclass(format('public.%I', c.table_name)) AND a.attname = c.column_name))
		ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	columns, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	for _, r := range references {
		listed = append(listed, r.table+"."+r.column)
	}
	slices.Sort(listed)
	slices.Sort(columns)
	if !slices.Equal(listed, columns) {
		missing := slices.DeleteFunc(slices.Clone(columns), func(c string) bool { return slices.Contains(listed, c) })
		extra := slices.DeleteFunc(slices.Clone(listed), func(c string) bool { return slices.Contains(columns, c) })
		t.Errorf("references.go does not list %v, and lists %v, which are not in the schema", missing, extra)
	}
}
