package librarycombine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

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
	p.service.batch = 1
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

// book writes a file into a library and returns its path.
func (p *pair) book(library int, name string) string {
	p.t.Helper()
	path := filepath.Join(scan[string](p, `SELECT path FROM media_folder_paths WHERE media_folder_id = $1`, library), name)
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
	var id int64
	if err := pgx.BeginFunc(p.t.Context(), p.pool, func(tx pgx.Tx) (err error) {
		id, err = p.service.Begin(p.t.Context(), tx, plan, 0)
		return err
	}); err != nil {
		p.t.Fatal(err)
	}
	return id
}

// finish runs the combine, and stops it a little later each time, as a server
// that restarts would.
func (p *pair) finish(id int64) (stops int) {
	p.t.Helper()
	for {
		ctx, stop := context.WithCancel(p.t.Context())
		reports := 0
		_, err := p.service.Run(ctx, id, func(int, int, string) {
			if reports++; reports > 1+stops/3 {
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
	queue := scanqueue.NewRepository(p.pool)
	if _, _, err := queue.Create(t.Context(), scanqueue.CreateInput{LibraryID: p.source, Mode: scanqueue.ModeLibrary, Trigger: "schedule"}); err != nil {
		t.Fatal(err)
	}

	if problem := func() error {
		_, err := p.service.Preview(t.Context(), p.target, p.target)
		return err
	}(); !reflect.DeepEqual(problem, &Refusal{Reason: RefusedSameLibrary, LibraryID: p.target}) {
		t.Errorf("a library with itself: %v", problem)
	}
	var revision string
	id := p.begin(func(plan *Plan) {
		revision = plan.Revision
		want := []Consequence{
			{Type: AccountsLoseAccess, Library: LibrarySource, Count: 2},
			{Type: AccountsLoseAccess, Library: LibraryTarget, Count: 1},
			{Type: GroupsLoseAccess, Library: LibrarySource, Count: 1},
			{Type: BooksBecomeVisible, Library: LibraryTarget, Format: "ebook", Reason: ReasonFormatOn, Count: 1},
			{Type: BooksInBoth, Count: 1},
			{Type: HomeRowsUpdated, Count: 1}, {Type: HomeRowsRemoved, Count: 1},
			{Type: LibraryRowsMoved, Count: 1}, {Type: LibraryRowsRemoved, Count: 1},
			{Type: CollectionsMoved, Count: 1}, {Type: CollectionsRemoved, Count: 1},
			{Type: RulesWidened, Count: 2},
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
	if run, err := queue.ClaimNextAccepted(t.Context(), 1000, 1000); err != nil || run != nil && run.MediaFolderID == p.source {
		t.Errorf("a worker claimed %+v, %v", run, err)
	}
	if err := catalog.CheckNotCombining(t.Context(), p.pool, p.source); !errors.Is(err, catalog.ErrLibraryCombining) {
		t.Errorf("an edit of a library that is being combined: %v", err)
	}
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
	p.want("the group", "{}", `SELECT library_ids FROM access_groups WHERE id = $1`, group)
	p.want("sessions that must be checked again", 3, `SELECT count(*) FROM users WHERE username LIKE $1 AND access_policy_revision > 1`, p.tag+"%")

	p.want("the rows", config(`-home home {"match": "all", "library_ids": [T]}
-more T {"library_ids": [T]}
-own T {}`), `SELECT string_agg(replace(id, $1, '') || ' ' || COALESCE(library_id::text, 'home') || ' ' || config, E'\n' ORDER BY id) FROM page_sections WHERE title = $1`, p.tag)
	p.want("the collections", config(`-kept-t kept {T}
-mine shelf-2 {T}
-theirs shelf {T}`), `SELECT string_agg(replace(id, $1, '') || ' ' || slug || ' ' || (SELECT array_agg(library_id)::text FROM library_collection_libraries WHERE collection_id = c.id), E'\n' ORDER BY id)
		FROM library_collections c WHERE title = $1`, p.tag)
	p.want("the rule of a collection", config(`{"library_ids": [T]}`), `SELECT query_definition FROM library_collections WHERE id = $1`, p.tag+"-mine")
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

// What profiles chose moves in both user stores, and a profile that saw only
// one of the libraries sees neither.
func TestCombineProfilesDB(t *testing.T) {
	for name, open := range map[string]func(t *testing.T, p *pair) userstore.UserStoreProvider{
		"postgres": func(_ *testing.T, p *pair) userstore.UserStoreProvider { return pgstore.NewPostgresProvider(p.pool) },
		"files": func(t *testing.T, _ *pair) userstore.UserStoreProvider {
			provider := userdb.NewSQLiteProvider(userdb.NewUserDBPool(userdb.PoolConfig{DataDir: t.TempDir()}))
			t.Cleanup(func() { _ = provider.Close() })
			return provider
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPair(t)
			p.use(open(t, p))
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

			id := p.begin(func(plan *Plan) {
				want := []Consequence{
					{Type: ProfilesLoseAccess, Library: LibrarySource, Count: 1}, {Type: ProfilesLoseAccess, Library: LibraryTarget, Count: 1},
					{Type: ProfilesHideLibrary, Count: 1}, {Type: ProfileSettingsMoved, Count: 3}, {Type: ProfileSettingsRemoved, Count: 1},
					{Type: PersonalCollections, Count: 1}, {Type: RulesWidened, Count: 1},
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
		})
	}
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
