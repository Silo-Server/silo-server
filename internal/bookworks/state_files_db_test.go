package bookworks

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// server is one Silo server with userdb.backend=sqlite. Servers of one test can
// share a directory.
type server struct {
	userstore.UserStore
	s    *shelf
	file *sql.DB
}

const fileUser, fileProfile = 7, "reader"

func (s *shelf) server(dir string) *server { return s.serverWith(dir, s.service) }

func (s *shelf) serverWith(dir string, moves userdb.BookMoves) *server {
	s.t.Helper()
	s.useFiles()
	pool := userdb.NewUserDBPool(userdb.PoolConfig{DataDir: dir})
	provider := userdb.NewSQLiteProvider(pool).WithBooks(moves)
	s.t.Cleanup(func() { _ = provider.Close() })
	store, err := provider.ForUser(context.Background(), fileUser)
	if err != nil {
		s.t.Fatal(err)
	}
	account, err := pool.Get(context.Background(), fileUser)
	if err != nil {
		s.t.Fatal(err)
	}
	return &server{UserStore: store, s: s, file: account.DB}
}

// fileServers counts the tests that need userdb.backend=sqlite, without which
// links are not noted. It is one setting for the whole database.
var fileServers struct {
	sync.Mutex
	tests int
}

func (s *shelf) useFiles() {
	s.t.Helper()
	fileServers.Lock()
	defer fileServers.Unlock()
	fileServers.tests++
	s.exec(`INSERT INTO server_settings (key, value) VALUES ('userdb.backend', 'sqlite') ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`)
	s.t.Cleanup(func() {
		fileServers.Lock()
		defer fileServers.Unlock()
		if fileServers.tests--; fileServers.tests == 0 {
			_, _ = s.pool.Exec(context.Background(), `DELETE FROM server_settings WHERE key = 'userdb.backend'`)
		}
	})
}

func (v *server) must(_ any, err error) {
	v.s.t.Helper()
	if err != nil {
		v.s.t.Fatal(err)
	}
}

// says puts an item in every list of the file, day being when.
func (v *server) says(collection, id string, day, place int) {
	v.s.t.Helper()
	at := time.Date(2026, 1, day, 12, 0, 0, 0, time.UTC)
	ctx := context.Background()
	v.must(v.AddFavoriteAt(ctx, fileProfile, id, at))
	v.must(v.AddToWatchlistAt(ctx, fileProfile, id, at))
	v.must(v.MarkNotInterested(ctx, fileProfile, id))
	v.must(nil, v.AddCollectionItem(ctx, collection, id, place))
}

// stored lists the rows of the file as they are, without applying anything.
func (v *server) stored() []string {
	v.s.t.Helper()
	rows, err := v.file.Query(`
		SELECT 'favorite ' || media_item_id || ' ' || substr(added_at, 1, 10) FROM favorites
		UNION ALL SELECT 'watchlist ' || media_item_id || ' ' || substr(added_at, 1, 10) FROM watchlist
		UNION ALL SELECT 'not interested ' || media_item_id FROM not_interested
		UNION ALL SELECT 'member ' || media_item_id || ' place ' || position FROM personal_collection_items
		ORDER BY 1`)
	if err != nil {
		v.s.t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var row string
		if err := rows.Scan(&row); err != nil {
			v.s.t.Fatal(err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		v.s.t.Fatal(err)
	}
	return out
}

func inFile(id string, day, place int) []string {
	return []string{
		fmt.Sprintf("favorite %s 2026-01-%02d", id, day),
		fmt.Sprintf("member %s place %d", id, place),
		"not interested " + id,
		fmt.Sprintf("watchlist %s 2026-01-%02d", id, day),
	}
}

func (v *server) wantStored(when string, groups ...[]string) {
	v.s.t.Helper()
	all := slices.Concat(groups...)
	slices.Sort(all)
	if got := v.stored(); !slices.Equal(got, all) {
		v.s.t.Fatalf("%s, the file has\n%q\nwant\n%q", when, got, all)
	}
}

func (v *server) collection() string {
	v.s.t.Helper()
	c, err := v.CreateCollection(context.Background(), userstore.CreateCollectionInput{CreatorProfileID: fileProfile, Name: "Shelf"})
	if err != nil {
		v.s.t.Fatal(err)
	}
	return c.ID
}

// The lists of an account in a file follow links, renames and merges that
// commit in PostgreSQL, also when the server stops in between.
func TestFileStateFollowsTheBookDB(t *testing.T) {
	s := newShelf(t)
	dir := t.TempDir()
	v := s.server(dir)
	shelf := v.collection()
	audio := s.add(book{title: "The Long Road", author: "Ada Marsh"})
	ebook := s.add(book{kind: kindEbook, title: "The Long Road", author: "Ada Marsh"})
	other := s.add(book{title: "Another Road", author: "Ada Marsh"})
	v.says(shelf, audio, 5, 7)
	v.says(shelf, ebook, 9, 2)
	v.says(shelf, other, 1, 4)

	// The link commits, and the server stops before the file knows.
	local := s.ensure(audio)
	unpaid := slices.Concat(inFile(audio, 5, 7), inFile(ebook, 9, 2), inFile(other, 1, 4))
	v.wantStored("right after the link", unpaid)

	// Started again, it stops while it moves the lists, and then when it notes
	// that they moved.
	v = s.server(dir)
	for _, step := range []string{"DELETE ON not_interested", "UPDATE ON book_state_cursor"} {
		if _, err := v.file.Exec(`CREATE TRIGGER stop BEFORE ` + step + ` BEGIN SELECT RAISE(ABORT, 'stopped'); END`); err != nil {
			t.Fatal(err)
		}
		if _, err := v.ListFavorites(t.Context(), fileProfile, 10, 0); err == nil {
			t.Fatal("a list was read although its moves could not be applied")
		}
		v.wantStored("after stopping at "+step, unpaid)
		if _, err := v.file.Exec(`DROP TRIGGER stop`); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{audio, ebook, local} {
		entry, err := v.GetFavorite(t.Context(), fileProfile, id)
		if err != nil || entry == nil || entry.MediaItemID != id {
			t.Fatalf("favorite by %s = %+v, %v; want it, by that ID", id, entry, err)
		}
	}
	v.wantStored("after the next read", inFile(local, 5, 2), inFile(other, 1, 4))

	// Renamed, and merged with the other book, while the server is away.
	s.claim(audio, 1, claimSourceFile)
	s.ensure(audio)
	s.ensure(other)
	s.claim(other, 1, claimSourceFile)
	named := s.ensure(other)
	if s.workOf(audio) != named {
		t.Fatal("the books did not merge")
	}
	// The other recording leaves again. Its old book keeps the state.
	s.claim(other, 2, claimSourceFile)
	left := s.ensure(other)
	v = s.server(dir)
	if listed, err := v.ListWatchlistByMediaItems(t.Context(), fileProfile, []string{audio, ebook, other, left}); err != nil || !listed[audio] || !listed[ebook] || listed[other] || listed[left] {
		t.Fatalf("on the watchlist: %v, %v; want the two editions of the first book", listed, err)
	}
	v.wantStored("after a rename, a merge and a split", inFile(named, 1, 2))

	// Removed through an edition, it stays removed.
	if removed, err := v.RemoveFromWatchlist(t.Context(), fileProfile, ebook); err != nil || !removed {
		t.Fatalf("removed = %v, %v", removed, err)
	}
	if entries, err := v.ListWatchlist(t.Context(), fileProfile, 10, 0); err != nil || len(entries) > 0 {
		t.Fatalf("watchlist = %v, %v; want it empty", entries, err)
	}
}

// A book that took its catalog ID leaves the old one free for another. State
// from before goes with the first book, state from after stays.
func TestFileStateKnowsWhichBookHadAnIDDB(t *testing.T) {
	s := newShelf(t)
	dir := t.TempDir()
	v, away := s.server(dir), s.server(t.TempDir())
	first := s.add(book{title: "The Long Road", author: "Ada Marsh", ids: map[string]string{"isbn": s.isbn(1)}})
	local := s.ensure(first)
	for _, each := range []*server{v, away} {
		each.must(each.AddFavorite(t.Context(), fileProfile, local))
	}
	s.claim(first, 1, claimSourceFile)
	named := s.ensure(first)
	v.must(v.ListFavorites(t.Context(), fileProfile, 10, 0))

	// A second recording with the same title and ISBN, by what its file says is
	// another author, is alone and has no catalog ID: it takes the free one.
	s.exec(`UPDATE media_item_provider_ids SET provider_id = $2 WHERE content_id = $1`, first, s.isbn(2))
	second := s.add(book{title: "The Long Road", author: "Tom Hale", ids: map[string]string{"isbn": s.isbn(1)}})
	if again := s.ensure(second); again != local {
		t.Fatalf("the second book is %s, want the free ID %s", again, local)
	}
	v.must(v.AddFavorite(t.Context(), fileProfile, second))
	for name, want := range map[*server][]string{v: {named, local}, away: {named}} {
		entries, err := name.ListFavorites(t.Context(), fileProfile, 10, 0)
		var got []string
		for _, entry := range entries {
			got = append(got, entry.MediaItemID)
		}
		slices.Sort(got)
		slices.Sort(want)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("favorites = %q, %v; want %q", got, err, want)
		}
	}

	// One book passes its catalog ID on to another, and the file learns of both
	// moves at once. Each book keeps its own dates and places.
	v = s.server(t.TempDir())
	shelf := v.collection()
	giver := s.add(book{title: "North", author: "Ida Lund", openLibrary: 4, source: claimSourceFile})
	taker := s.add(book{title: "South", author: "Per Holm", openLibrary: 3, source: claimSourceFile})
	passed, before := s.ensure(giver), s.ensure(taker)
	v.says(shelf, passed, 4, 8)
	v.says(shelf, before, 2, 6)
	s.claim(giver, 5, claimSourceFile)
	after := s.ensure(giver)
	s.claim(taker, 4, claimSourceFile)
	if got := s.ensure(taker); got != passed || before >= passed {
		t.Fatalf("%s became %s, want the later ID %s", before, got, passed)
	}
	v.must(v.ListFavorites(t.Context(), fileProfile, 10, 0))
	v.wantStored("after an ID was passed on", inFile(after, 4, 8), inFile(passed, 2, 6))
}

// lateMoves answers with what was true before then ran, once: the answer a
// server acts on while another one links a book and applies the move.
type lateMoves struct {
	*Service
	then func()
}

func (m *lateMoves) StateItems(ctx context.Context, ids []string) (map[string]string, int64, error) {
	state, last, err := m.Service.StateItems(ctx, ids)
	if then := m.then; then != nil {
		m.then = nil
		then()
	}
	return state, last, err
}

// restlessMoves makes another book move after each answer.
type restlessMoves struct {
	*Service
	move func()
}

func (m *restlessMoves) StateItems(ctx context.Context, ids []string) (map[string]string, int64, error) {
	defer m.move()
	return m.Service.StateItems(ctx, ids)
}

func (m *restlessMoves) StateMoves(ctx context.Context, held []string, after int64, ids []string) (moved, state map[string]string, last int64, err error) {
	defer m.move()
	return m.Service.StateMoves(ctx, held, after, ids)
}

// While a server groups a library, a book moves at any moment. Lists can still be
// read and written.
func TestFileStateKeepsUpWithMovingBooksDB(t *testing.T) {
	s := newShelf(t)
	moves := 0
	v := s.serverWith(t.TempDir(), &restlessMoves{Service: s.service, move: func() {
		moves++
		s.ensure(s.add(book{title: fmt.Sprintf("Moving %d", moves), author: "Tom Hale"}))
	}})
	edition := s.add(book{title: "The Long Road", author: "Ada Marsh"})
	v.must(v.AddFavorite(t.Context(), fileProfile, edition))
	work := s.ensure(edition)
	if listed, err := v.ListFavorites(t.Context(), fileProfile, 10, 0); err != nil || len(listed) != 1 || listed[0].MediaItemID != work {
		t.Fatalf("favorites = %v, %v; want the book %s", listed, err, work)
	}
	if removed, err := v.RemoveFavorite(t.Context(), fileProfile, edition); err != nil || !removed {
		t.Fatalf("removed = %v, %v", removed, err)
	}
}

// A write is about to use an edition's ID when another server links the edition
// and moves the file's lists. The write goes to the book.
func TestFileStateWriteStartsOverDB(t *testing.T) {
	// Not in parallel: moves of other tests would make the first comparison
	// fail, and the one in the write's own transaction would go untested.
	skipWithoutDatabase(t)
	s := openShelf(t)
	dir := t.TempDir()
	late := &lateMoves{Service: s.service}
	v, other := s.serverWith(dir, late), s.server(dir)

	// The other server is done before this one compares the cursor.
	second := s.add(book{title: "Harbor", author: "Tom Hale"})
	late.then = func() {
		s.ensure(second)
		other.must(other.ListFavorites(t.Context(), fileProfile, 10, 0))
	}
	v.must(nil, v.AddCollectionItem(t.Context(), "shelf", second, 3))
	member := []string{fmt.Sprintf("member %s place 3", s.workOf(second))}
	v.wantStored("after an insert", member)

	// The other server is still writing, so this one compares the cursor, finds
	// it unchanged, and waits for the file.
	edition := s.add(book{title: "The Long Road", author: "Ada Marsh"})
	v.must(v.AddToWatchlist(t.Context(), fileProfile, edition))
	late.then = func() {
		file, err := other.file.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		run := func(sql string, args ...any) {
			if _, err := file.ExecContext(context.Background(), sql, args...); err != nil {
				t.Errorf("%s: %v", sql, err)
			}
		}
		run(`BEGIN IMMEDIATE`)
		work := s.ensure(edition)
		time.AfterFunc(100*time.Millisecond, func() {
			defer func() { _ = file.Close() }()
			run(`UPDATE watchlist SET media_item_id = ? WHERE media_item_id = ?`, work, edition)
			run(`UPDATE book_state_cursor SET last_move = last_move + 1`)
			run(`COMMIT`)
		})
	}
	if removed, err := v.RemoveFromWatchlist(t.Context(), fileProfile, edition); err != nil || !removed {
		t.Fatalf("removed = %v, %v", removed, err)
	}
	v.wantStored("after a removal", member)
}

// Two servers use one account's file while its books are linked. Every favorite
// ends on its book once, and everything removed stays removed.
func TestFileStateRacesLinksOnTwoServersDB(t *testing.T) {
	s := newShelf(t)
	dir := t.TempDir()
	servers := []*server{s.server(dir), s.server(dir)}
	const rounds = 24
	var acts []func() error
	pairs := make([][]string, rounds)
	for round := range rounds {
		title := fmt.Sprintf("Race %d", round)
		pair := []string{
			s.add(book{title: title, author: "Ada Marsh"}),
			s.add(book{kind: kindEbook, title: title, author: "Ada Marsh"}),
		}
		pairs[round] = pair
		one, two := servers[round%2], servers[(round+1)%2]
		one.must(one.AddFavorite(t.Context(), fileProfile, pair[0]))
		one.must(one.AddToWatchlist(t.Context(), fileProfile, pair[1]))
		acts = append(acts,
			func() error { _, err := s.service.EnsureWork(t.Context(), pair[round%2]); return err },
			func() error { _, err := one.AddFavorite(t.Context(), fileProfile, pair[1]); return err },
			func() error { _, err := two.RemoveFromWatchlist(t.Context(), fileProfile, pair[0]); return err },
			func() error { _, err := two.RemoveFromWatchlist(t.Context(), fileProfile, pair[1]); return err },
			func() error { _, err := two.ListFavorites(t.Context(), fileProfile, 100, 0); return err },
		)
	}
	s.race(acts...)
	entries, err := servers[1].ListFavorites(t.Context(), fileProfile, 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got, want []string
	for _, entry := range entries {
		got = append(got, entry.MediaItemID)
	}
	for _, pair := range pairs {
		want = append(want, s.workOf(pair[0]))
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("favorites = %q, want each book once: %q", got, want)
	}
	if back, err := servers[0].ListWatchlist(t.Context(), fileProfile, 100, 0); err != nil || len(back) > 0 {
		t.Fatalf("removed watchlist entries are back: %v, %v", back, err)
	}
}
