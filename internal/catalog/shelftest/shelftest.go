// Package shelftest puts a few books, other titles and viewers with limits into
// a test database, for tests that a read of titles shows a book only to those who
// may see one of its editions. It states that rule itself, apart from the SQL
// under test.
package shelftest

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// The item types of the shelf.
const (
	Book      = "book"
	Audiobook = "audiobook"
	Ebook     = "ebook"
	Movie     = "movie"
	Series    = "series"
)

const excludedTag = "gore"

// Item is an item judged by its own row: an edition of a book, or a title that
// is not a book.
type Item struct {
	Kind      string
	Libraries []string
	Age       int // of its rating, 0 for unrated
	Advisory  int // 0 for none
	Tagged    bool
}

// Viewer is a viewer's access.
type Viewer struct {
	Name              string
	ceiling, advisory int
	noTagged          bool
	allowed, disabled []string
	without           string // an item type their client never shows
}

// Sees is the rule for one item: every limit, on this item.
func (v Viewer) Sees(item Item) bool {
	in := func(libraries []string) bool {
		return slices.ContainsFunc(item.Libraries, func(library string) bool { return slices.Contains(libraries, library) })
	}
	switch {
	case len(item.Libraries) == 0, v.allowed != nil && !in(v.allowed), in(v.disabled), v.without == item.Kind:
		return false
	case v.ceiling > 0 && (item.Age == 0 || item.Age > v.ceiling), v.advisory > 0 && item.Advisory > v.advisory:
		return false
	}
	return !v.noTagged || !item.Tagged
}

// Within is the viewer on the page of one library.
func (v Viewer) Within(library string) Viewer {
	if v.allowed == nil || slices.Contains(v.allowed, library) {
		v.allowed = []string{library}
	} else {
		v.allowed = []string{}
	}
	return v
}

// Shelf is what New put into the database.
type Shelf struct {
	Pool      *pgxpool.Pool
	Prefix    string
	Libraries map[string]int
	UserID    int
	ProfileID string
	// Books are the editions of each book, and Others every other title. An
	// audiobook or ebook among them has no book yet.
	Books  map[string][]Item
	Others map[string]Item
	// Viewers are one without limits, one with each limit and one with each two.
	Viewers []Viewer
}

// ID is the content ID of a book or other title. Edition is the one of an edition.
func (s *Shelf) ID(name string) string { return s.Prefix + "-" + strings.ReplaceAll(name, " ", "-") }

// Edition returns the content ID of a book's edition.
func (s *Shelf) Edition(book string, i int) string { return fmt.Sprintf("%s-edition%d", s.ID(book), i) }

// Filter is the viewer's access as requests carry it.
func (s *Shelf) Filter(v Viewer) catalog.AccessFilter {
	filter := catalog.AccessFilter{UserID: s.UserID, ProfileID: s.ProfileID}
	if v.ceiling > 0 {
		filter.MaxContentRating = "PG-13"
	}
	filter.MaxAdvisoryAge = v.advisory
	if v.noTagged {
		filter.MaturityLimits = filter.WithExcludedTags([]string{excludedTag})
	}
	if v.allowed != nil {
		filter.AllowedLibraryIDs = s.libraryIDs(v.allowed)
	}
	if v.disabled != nil {
		filter.DisabledLibraryIDs = s.libraryIDs(v.disabled)
	}
	if v.without != "" {
		filter.ExcludedMediaTypes = []string{v.without}
	}
	return filter
}

func (s *Shelf) libraryIDs(names []string) []int {
	ids := make([]int, len(names))
	for i, name := range names {
		ids[i] = s.Libraries[name]
	}
	return ids
}

// Titles returns what a list of titles shows the viewer, in ID order: each book
// once and every other title. With kinds it keeps to those, where the kind of a
// book is that of an edition the viewer may see.
func (s *Shelf) Titles(v Viewer, kinds ...string) []string {
	shows := func(item Item) bool { return v.Sees(item) && (len(kinds) == 0 || slices.Contains(kinds, item.Kind)) }
	titles := []string{}
	for name, item := range s.Others {
		if shows(item) {
			titles = append(titles, s.ID(name))
		}
	}
	for name, editions := range s.Books {
		if v.without != Book && slices.ContainsFunc(editions, shows) {
			titles = append(titles, s.ID(name))
		}
	}
	slices.Sort(titles)
	return titles
}

// Editions returns what a list of editions shows the viewer, in ID order: every
// audiobook or ebook of the kind, whether it has a book or not.
func (s *Shelf) Editions(v Viewer, kind string) []string {
	ids := []string{}
	s.eachItem(func(id string, item Item) {
		if item.Kind == kind && v.Sees(item) {
			ids = append(ids, id)
		}
	})
	slices.Sort(ids)
	return ids
}

// Played are the IDs that plays are recorded under: of all but books.
func (s *Shelf) Played() []string {
	var ids []string
	s.eachItem(func(id string, _ Item) { ids = append(ids, id) })
	return ids
}

// InNoLibrary are the IDs of the items without a library, books among them. Only a
// read by ID finds those.
func (s *Shelf) InNoLibrary() []string {
	var ids []string
	s.eachItem(func(id string, item Item) {
		if len(item.Libraries) == 0 {
			ids = append(ids, id)
		}
	})
	for name, editions := range s.Books {
		if !slices.ContainsFunc(editions, func(item Item) bool { return len(item.Libraries) > 0 }) {
			ids = append(ids, s.ID(name))
		}
	}
	return ids
}

func (s *Shelf) eachItem(do func(id string, item Item)) {
	for name, item := range s.Others {
		do(s.ID(name), item)
	}
	for name, editions := range s.Books {
		for i, item := range editions {
			do(s.Edition(name, i), item)
		}
	}
}

// Exec runs a statement and fails the test when it fails.
func (s *Shelf) Exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := s.Pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// New fills a shelf and removes it after the test. It skips the test when
// SILO_TEST_DATABASE_URL is not set.
//
// The books have editions that each pass a different half of the limits, so a rule
// that reads the book's own empty rating, or that lets two editions share the
// work, shows one of them to a viewer who may not see it.
func New(t *testing.T) *Shelf {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	a, b, both := []string{"a"}, []string{"b"}, []string{"a", "b"}
	s := &Shelf{
		Pool: pool, Prefix: fmt.Sprintf("shelf%d", time.Now().UnixNano()), ProfileID: "shelf", Libraries: map[string]int{},
		Books: map[string][]Item{
			"fine":              {{Audiobook, a, 8, 8, false}, {Ebook, a, 8, 8, false}},
			"adult":             {{Audiobook, a, 17, 16, false}, {Ebook, b, 17, 16, false}},
			"unrated":           {{Ebook, a, 0, 0, false}},
			"rating or library": {{Audiobook, a, 17, 8, false}, {Ebook, b, 8, 8, false}},
			"advice or library": {{Audiobook, a, 8, 16, false}, {Ebook, b, 8, 8, false}},
			"tag or library":    {{Audiobook, a, 8, 8, true}, {Ebook, b, 8, 8, false}},
			"rating or advice":  {{Audiobook, a, 8, 16, false}, {Ebook, a, 17, 8, false}},
			"rating or tag":     {{Audiobook, b, 8, 8, true}, {Ebook, b, 17, 8, false}},
			"advice or tag":     {{Audiobook, a, 8, 16, false}, {Ebook, a, 8, 8, true}},
			"in both libraries": {{Audiobook, both, 8, 8, false}, {Ebook, b, 17, 16, false}},
			"two recordings":    {{Audiobook, a, 8, 8, false}, {Ebook, a, 8, 8, false}, {Audiobook, a, 8, 16, false}},
			"in no library":     {{Audiobook, nil, 8, 8, false}},
		},
		Others: map[string]Item{
			"movie fine":   {Movie, a, 8, 8, false},
			"movie adult":  {Movie, a, 17, 16, false},
			"movie tagged": {Movie, b, 8, 8, true},
			"series fine":  {Series, both, 8, 0, false},
			"loose fine":   {Audiobook, b, 8, 8, false},
			"loose adult":  {Ebook, a, 17, 16, false},
			"loose gone":   {Ebook, nil, 8, 8, false},
		},
	}
	t.Cleanup(func() {
		for _, sql := range []string{
			`DELETE FROM media_items WHERE content_id LIKE $1 || '%'`, `DELETE FROM media_folders WHERE name LIKE $1 || '%'`,
			`DELETE FROM people WHERE name LIKE $1 || '%'`, `DELETE FROM users WHERE username = $1`,
		} {
			_, _ = pool.Exec(ctx, sql, s.Prefix)
		}
	})
	for _, name := range both {
		var id int
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled, book_formats) VALUES ('books', $1, true, '{audiobook,ebook}') RETURNING id`, s.Prefix+name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		s.Libraries[name] = id
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, password_hash, role) VALUES ($1, '', 'user') RETURNING id`, s.Prefix).Scan(&s.UserID); err != nil {
		t.Fatal(err)
	}
	s.Exec(t, `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, $1)`, s.ProfileID, s.UserID)

	add := func(id string, item Item) {
		t.Helper()
		tags := []string{}
		if item.Tagged {
			tags = []string{excludedTag}
		}
		s.Exec(t, `INSERT INTO media_items (content_id, type, status, title, poster_path, genres, content_rating_age, advisory_age, custom_tags)
			VALUES ($1, $2, 'matched', $1, $1 || '/poster', '{}', NULLIF($3, 0), NULLIF($4, 0), $5)`, id, item.Kind, item.Age, item.Advisory, tags)
		for _, library := range item.Libraries {
			s.Exec(t, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, s.Libraries[library])
		}
	}
	for name := range s.Books {
		add(s.ID(name), Item{Kind: Book})
	}
	s.eachItem(add)
	for name, editions := range s.Books {
		for i := range editions {
			s.Exec(t, `INSERT INTO book_editions (edition_content_id, work_content_id, link_source) VALUES ($1, $2, 'manual')`, s.Edition(name, i), s.ID(name))
			// The link comes after the membership here, so state it again.
			s.Exec(t, `UPDATE media_item_libraries SET first_seen_at = now() WHERE content_id = $1`, s.Edition(name, i))
		}
	}

	limits := []struct {
		name string
		set  func(*Viewer)
	}{
		{"rating", func(v *Viewer) { v.ceiling = 13 }},
		{"age", func(v *Viewer) { v.advisory = 10 }},
		{"tag", func(v *Viewer) { v.noTagged = true }},
		{"allowed a", func(v *Viewer) { v.allowed = a }},
		{"allowed b", func(v *Viewer) { v.allowed = b }},
		{"disabled a", func(v *Viewer) { v.disabled = a }},
		{"disabled b", func(v *Viewer) { v.disabled = b }},
		{"no audiobooks", func(v *Viewer) { v.without = Audiobook }},
	}
	s.Viewers = []Viewer{{Name: "no limits"}}
	for i, limit := range limits {
		one := Viewer{Name: limit.name}
		limit.set(&one)
		s.Viewers = append(s.Viewers, one)
		for _, other := range limits[i+1:] {
			two := one
			two.Name += " and " + other.name
			other.set(&two)
			s.Viewers = append(s.Viewers, two)
		}
	}
	return s
}

// DescribeBy stores that the book has its text from its i-th edition.
func (s *Shelf) DescribeBy(t *testing.T, book string, i int) {
	t.Helper()
	s.Exec(t, `INSERT INTO book_works (work_content_id, source_edition_id) VALUES ($1, $2)`, s.ID(book), s.Edition(book, i))
	s.Exec(t, `UPDATE book_editions SET shown_order = 1 WHERE edition_content_id = $1`, s.Edition(book, i))
}
