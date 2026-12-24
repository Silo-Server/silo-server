package bookworks

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/contentid"
)

// worldBook is one edition of a random library. Its titles, positions, IDs and
// folders come from small pools, so that most books of a world are related,
// and often in ways that contradict each other. A number of 0 means none.
type worldBook struct {
	kind, title, author, series string
	index, openLibrary          int
	hardcover, isbn             int
	fromFile, identified        bool
	dir                         string
	held                        bool
}

type world struct {
	books              []worldBook
	ignored, confirmed [][2]int
	// manual holds the pairs an admin links by hand once the world settled:
	// the first book to the second one's work.
	manual [][2]int
	// after is the library's second state: some books with other IDs, or gone
	// for now.
	after []worldBook
}

func pick[T any](r *rand.Rand, from ...T) T { return from[r.IntN(len(from))] }

func randomWorld(seed uint64) world {
	r := rand.New(rand.NewPCG(seed, 1))
	ids := func(b *worldBook) {
		b.openLibrary, b.hardcover = pick(r, 0, 0, 0, 1, 2, 3), pick(r, 0, 0, 0, 0, 1, 2)
		b.fromFile = r.IntN(4) == 0
	}
	var w world
	for range 2 + r.IntN(5) {
		b := worldBook{
			kind:   pick(r, kindAudiobook, kindAudiobook, kindEbook),
			title:  pick(r, "Roads", "Roads", "Roads Part 1", "Roads Part 2", "Roads Trilogy", "Harbor", "Lanterns"),
			author: pick(r, "Ada Marsh", "Ada Marsh", "Ada Marsh", "Ben Ford", ""),
			dir:    pick(r, "a", "a/audio", "b", "b", "c", "c/audio", "d", "e", "f"),
		}
		if r.IntN(2) == 0 {
			b.series, b.index = "Roads", pick(r, 0, 1, 1, 2)
		}
		ids(&b)
		// A type holds each ISBN once.
		b.isbn = pick(r, 0, 0, 0, 1, 2)
		if slices.ContainsFunc(w.books, func(o worldBook) bool { return o.kind == b.kind && o.isbn == b.isbn }) {
			b.isbn = 0
		}
		w.books = append(w.books, b)
	}
	pairs := func(chance int) (pairs [][2]int) {
		for i := range w.books {
			for j := range i {
				if r.IntN(chance) == 0 {
					pairs = append(pairs, [2]int{i, j})
				}
			}
		}
		return pairs
	}
	w.ignored, w.manual = pairs(10), pairs(15)
	for _, pair := range pairs(15) {
		if !slices.Contains(w.ignored, pair) {
			w.confirmed = append(w.confirmed, pair)
		}
	}
	w.after = slices.Clone(w.books)
	for i := range w.after {
		if r.IntN(3) == 0 {
			ids(&w.after[i])
			w.after[i].identified = r.IntN(3) == 0
		}
		w.after[i].held = r.IntN(10) == 0
	}
	return w
}

func (w world) String() string {
	var b strings.Builder
	for i := range w.books {
		fmt.Fprintf(&b, "%d: %+v\n   then %+v\n", i, w.books[i], w.after[i])
	}
	fmt.Fprintf(&b, "ignored %v, confirmed %v, linked by hand %v", w.ignored, w.confirmed, w.manual)
	return b.String()
}

// groupsOf names each book's group by the first book in it.
func groupsOf(works []string) string {
	groups := make([]string, len(works))
	for i, work := range works {
		groups[i] = "-"
		if work != "" {
			groups[i] = fmt.Sprint(slices.Index(works, work))
		}
	}
	return strings.Join(groups, " ")
}

const (
	settlePasses   = 2 // one to settle, one to see that nothing changes
	settleWorlds   = 2000
	settleWorldsDB = 12
)

// settle processes every book in random orders until a pass changes nothing,
// and reports whether one did within settlePasses.
func settle(r *rand.Rand, count int, ensure func(int), works func() []string) (settled bool, passes int) {
	before := works()
	for passes = range settlePasses {
		for _, i := range r.Perm(count) {
			ensure(i)
		}
		after := works()
		if slices.Equal(before, after) {
			return true, passes + 1
		}
		before = after
	}
	return false, settlePasses
}

// settleOnShelf builds the world in a library of its own, settles it, changes
// it, settles it again, and returns the groups after each.
func settleOnShelf(t *testing.T, w world, order uint64) (first, second string) {
	s := openShelf(t)
	r := rand.New(rand.NewPCG(order, 2))
	ids := make([]string, len(w.books))
	for i, b := range w.books {
		ids[i] = s.add(s.worldBook(i, b))
	}
	decide := func(pairs [][2]int, decision string) {
		for _, pair := range pairs {
			s.exec(`INSERT INTO literary_work_match_decisions (source_content_id, target_content_id, decision) VALUES ($1, $2, $3)`, ids[pair[0]], ids[pair[1]], decision)
		}
	}
	decide(w.ignored, "ignored")
	decide(w.confirmed, "confirmed")
	ensure := func(i int) { s.ensure(ids[i]) }
	works := func() []string {
		out := make([]string, len(ids))
		for i, id := range ids {
			out[i] = s.workOf(id)
		}
		return out
	}
	settled := func() string {
		t.Helper()
		if ok, passes := settle(r, len(ids), ensure, works); !ok {
			t.Fatalf("still changing after %d passes: %q\n%s", passes, works(), w)
		}
		return groupsOf(works())
	}
	first = settled()
	for _, pair := range w.manual {
		s.exec(`UPDATE book_editions SET link_source = 'manual', work_content_id = (SELECT work_content_id FROM book_editions WHERE edition_content_id = $2)
			WHERE edition_content_id = $1`, ids[pair[0]], ids[pair[1]])
	}
	s.exec(`DELETE FROM media_items w USING book_works bw WHERE bw.work_content_id = w.content_id
		AND bw.source_edition_id = ANY($1) AND NOT EXISTS (SELECT 1 FROM book_editions be WHERE be.work_content_id = w.content_id)`, ids)
	for i, b := range w.after {
		s.exec(`DELETE FROM media_item_work_ids WHERE content_id = $1`, ids[i])
		s.claims(ids[i], s.worldBook(i, b))
		if b.identified {
			s.exec(`UPDATE media_items SET identity_chosen_at = now() WHERE content_id = $1`, ids[i])
		}
		if b.held {
			s.exec(`DELETE FROM media_item_libraries WHERE content_id = $1`, ids[i])
		}
	}
	return first, settled()
}

// memoryLibrary is a library that load reads and decide changes without a
// database.
type memoryLibrary struct {
	editions           []*edition
	works              []*work
	confirmed, ignored []pair
	now                time.Time
}

func (l *memoryLibrary) tick() time.Time {
	l.now = l.now.Add(time.Minute)
	return l.now
}

func newMemoryLibrary(w world) *memoryLibrary {
	l := &memoryLibrary{now: time.Unix(0, 0)}
	for i, b := range w.books {
		e := &edition{
			id: fmt.Sprintf("e%d", i), kind: b.kind, title: strings.ToLower(b.title), author: personKey(b.author), series: strings.ToLower(b.series),
			createdAt: l.tick(), inLibrary: true, folder: "/lib/" + b.dir, rootPath: fmt.Sprintf("/lib/%s/%d", b.dir, i), editionIDs: map[string]string{},
		}
		if b.index != 0 {
			e.seriesIndex = new(float64(b.index))
		}
		if b.isbn != 0 {
			e.editionIDs["isbn"] = fmt.Sprint(b.isbn)
		}
		e.claims = b.claims()
		l.editions = append(l.editions, e)
	}
	for _, p := range w.confirmed {
		l.confirmed = append(l.confirmed, pairOf(l.editions[p[0]].id, l.editions[p[1]].id))
	}
	for _, p := range w.ignored {
		l.ignored = append(l.ignored, pairOf(l.editions[p[0]].id, l.editions[p[1]].id))
	}
	return l
}

func (b worldBook) claims() (claims []claim) {
	source := ""
	if b.fromFile {
		source = claimSourceFile
	}
	if b.openLibrary != 0 {
		claims = append(claims, newClaim(contentid.ProviderOpenLibrary, fmt.Sprintf("OL%dW", b.openLibrary), source))
	}
	if b.hardcover != 0 {
		claims = append(claims, newClaim(contentid.ProviderHardcover, fmt.Sprint(b.hardcover), source))
	}
	return claims
}

// change brings the library to the world's second state.
func (l *memoryLibrary) change(w world) {
	for _, p := range w.manual {
		l.editions[p[0]].workID, l.editions[p[0]].linkSource = l.editions[p[1]].workID, linkManual
	}
	l.works = slices.DeleteFunc(l.works, func(w *work) bool { return len(l.members(w.id)) == 0 })
	for i, b := range w.after {
		e := l.editions[i]
		e.claims, e.inLibrary = b.claims(), !b.held
		if b.identified {
			e.identityChosenAt = new(l.tick())
		}
	}
}

func (l *memoryLibrary) members(workID string) (ids []string) {
	for _, e := range l.editions {
		if e.workID == workID {
			ids = append(ids, e.id)
		}
	}
	return ids
}

func (l *memoryLibrary) editionsByID(ids []string) (found []*edition) {
	for _, e := range l.editions {
		if slices.Contains(ids, e.id) {
			found = append(found, e)
		}
	}
	return found
}

func (l *memoryLibrary) ensure(t *testing.T, id string) {
	t.Helper()
	st, err := load(t.Context(), memoryReader{l}, id)
	if err != nil {
		t.Fatal(err)
	}
	if !st.editions[id].inLibrary {
		return
	}
	groups := st.decide()
	move := func(from, to string) {
		for _, e := range l.editions {
			if e.workID == from {
				e.workID = to
			}
		}
	}
	for _, g := range groups {
		for _, from := range g.dissolve {
			move(from.id, g.work.id)
			l.works = slices.DeleteFunc(l.works, func(w *work) bool { return w.id == from.id })
		}
	}
	for _, g := range groups {
		if g.rename != "" {
			move(g.work.id, g.rename)
			g.work.id = g.rename
		}
		if g.rename != "" || g.confirmAnchor {
			g.work.anchoredAt = l.tick()
		}
	}
	for _, g := range groups {
		if g.work == nil {
			g.work = &work{id: "made-" + g.editions[0].id, createdAt: g.editions[0].createdAt, anchoredAt: l.tick()}
			if len(g.newIDs) > 0 {
				g.work.id = g.newIDs[0]
			}
			l.works = append(l.works, g.work)
		}
		for i, e := range g.editions {
			e.workID = g.work.id
			e.linkSource, _ = g.links[i].link()
		}
	}
}

func (l *memoryLibrary) workIDs() []string {
	ids := make([]string, len(l.editions))
	for i, e := range l.editions {
		ids[i] = e.workID
	}
	return ids
}

type memoryReader struct{ *memoryLibrary }

func (r memoryReader) editions(_ context.Context, ids []string) ([]*edition, error) {
	return r.editionsByID(ids), nil
}

func (r memoryReader) related(_ context.Context, editions []*edition, workIDs []string) (ids []string, _ error) {
	for _, o := range r.memoryLibrary.editions {
		if slices.ContainsFunc(workIDs, o.names) || slices.ContainsFunc(editions, func(e *edition) bool {
			return slices.ContainsFunc(e.claims, func(c claim) bool { return o.names(c.contentID) }) ||
				e.editionIDs["isbn"] != "" && e.editionIDs["isbn"] == o.editionIDs["isbn"] ||
				e.author != "" && e.author == o.author && (e.title == o.title ||
					e.series != "" && e.series == o.series && e.seriesIndex != nil && o.seriesIndex != nil && *e.seriesIndex == *o.seriesIndex)
		}) {
			ids = append(ids, o.id)
		}
	}
	return ids, nil
}

func (r memoryReader) folderBooks(_ context.Context, folders []string) (map[string][]string, error) {
	books := make(map[string][]string)
	for _, folder := range folders {
		for _, e := range r.memoryLibrary.editions {
			if strings.HasPrefix(e.folder+"/", folder+"/") {
				books[folder] = append(books[folder], e.id)
			}
		}
	}
	return books, nil
}

func (r memoryReader) works(_ context.Context, ids []string) (works []*work, held []string, _ error) {
	for _, w := range r.memoryLibrary.works {
		if slices.Contains(ids, w.id) {
			w.members = r.members(w.id)
			works, held = append(works, w), append(held, w.id)
		}
	}
	return works, held, nil
}

func (r memoryReader) decisions(_ context.Context, ids []string) (confirmed, ignored []pair, _ error) {
	with := func(pairs []pair) []pair {
		return slices.DeleteFunc(slices.Clone(pairs), func(p pair) bool { return !slices.Contains(ids, p[0]) && !slices.Contains(ids, p[1]) })
	}
	return with(r.confirmed), with(r.ignored), nil
}

// Settling says nothing about whether the grouping is right. Each case is a
// library, what changes in it, and the groups and works wanted after both.
func TestDecideGroups(t *testing.T) {
	road := func(title string, change func(*worldBook)) worldBook {
		b := worldBook{kind: kindAudiobook, title: title, author: "Ada Marsh", dir: title}
		change(&b)
		return b
	}
	work := func(openLibrary, hardcover int) func(*worldBook) {
		return func(b *worldBook) { b.openLibrary, b.hardcover = openLibrary, hardcover }
	}
	inSeries := func(b *worldBook) { b.series, b.index = "Roads", 1 }
	tests := []struct {
		name          string
		before, after []worldBook
		manual        [][2]int
		groups        string
		works         []string // checked where not empty
	}{
		{
			name:   "one book cannot join the parts of another recording",
			before: []worldBook{road("Roads", inSeries), road("Roads Part 1", inSeries), road("Roads Part 2", inSeries)},
			groups: "0 0 2",
		},
		{
			name:   "a refresh names the work of another book",
			before: []worldBook{road("One", work(1, 0)), road("Two", work(2, 0))},
			after:  []worldBook{road("One", work(2, 0)), road("Two", work(2, 0))},
			groups: "0 1", works: []string{"book-ol-1", "book-ol-2"},
		},
		{
			name:   "a refresh ties two works of one catalog through another",
			before: []worldBook{road("One", work(1, 0)), road("Two", work(2, 0))},
			after:  []worldBook{road("One", work(1, 5)), road("Two", work(2, 5))},
			groups: "0 1", works: []string{"book-ol-1", "book-ol-2"},
		},
		{
			name:   "a refresh ties works of two catalogs",
			before: []worldBook{road("One", work(1, 0)), road("Two", work(0, 5))},
			after:  []worldBook{road("One", work(1, 5)), road("Two", work(0, 5))},
			groups: "0 0", works: []string{"book-ol-1", "book-ol-1"},
		},
		{
			name:   "no edition names the work any more",
			before: []worldBook{road("One", work(1, 0)), road("Two", work(1, 0))},
			after:  []worldBook{road("One", work(2, 0)), road("Two", work(0, 0))},
			groups: "0 0", works: []string{"book-ol-1", "book-ol-1"},
		},
		{
			name:   "a file names the work of another book",
			before: []worldBook{road("One", work(1, 0)), road("Two", work(2, 0))},
			after:  []worldBook{road("One", func(b *worldBook) { b.openLibrary, b.fromFile = 2, true }), road("Two", work(2, 0))},
			groups: "0 0", works: []string{"book-ol-2", "book-ol-2"},
		},
		{
			name:   "an admin identifies two editions of one book as others",
			before: []worldBook{road("One", work(1, 0)), road("Two", work(1, 0))},
			after: []worldBook{
				road("One", func(b *worldBook) { b.openLibrary, b.identified = 2, true }),
				road("Two", func(b *worldBook) { b.openLibrary, b.identified = 3, true }),
			},
			manual: [][2]int{{1, 0}},
			groups: "0 1", works: []string{"book-ol-2", "book-ol-3"},
		},
		{
			name:   "an ID ties two books that an admin linked by hand",
			before: []worldBook{road("One", work(0, 0)), road("Two", work(0, 0))},
			after:  []worldBook{road("One", work(3, 0)), road("Two", work(3, 0))},
			manual: [][2]int{{0, 0}, {1, 1}},
			groups: "0 1", works: []string{"book-ol-3"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := world{books: tt.before, after: tt.after, manual: tt.manual}
			l := newMemoryLibrary(w)
			for _, e := range l.editions {
				l.ensure(t, e.id)
			}
			// The editions are related, so one of them settles them all.
			if tt.after != nil {
				l.change(w)
				l.ensure(t, l.editions[0].id)
			}
			got := l.workIDs()
			if groupsOf(got) != tt.groups {
				t.Fatalf("groups = %q, want %q", groupsOf(got), tt.groups)
			}
			for i, want := range tt.works {
				if got[i] != want {
					t.Errorf("work of book %d = %s, want %s", i, got[i], want)
				}
			}
		})
	}
}

// Whatever a library holds, processing its editions in any order must reach
// one grouping, with the same works, and stay there. Each random library is
// settled, changed the way refreshes and an admin change one, and settled
// again.
func TestDecideSettles(t *testing.T) {
	for seed := range uint64(settleWorlds) {
		w := randomWorld(seed)
		var outcomes [2]string
		for order := range outcomes {
			l := newMemoryLibrary(w)
			r := rand.New(rand.NewPCG(uint64(order), 2))
			ensure := func(i int) { l.ensure(t, l.editions[i].id) }
			for _, step := range []func(){func() {}, func() { l.change(w) }} {
				step()
				before := l.workIDs()
				settled, passes := settle(r, len(l.editions), ensure, l.workIDs)
				if !settled {
					t.Fatalf("seed %d: still changing after %d passes, from %q to %q\n%s", seed, passes, before, l.workIDs(), w)
				}
				outcomes[order] += fmt.Sprintf("%s %q; ", groupsOf(l.workIDs()), l.workIDs())
				checkGroups(t, seed, w, l)
			}
		}
		if outcomes[0] != outcomes[1] {
			t.Fatalf("seed %d: two orders differ:\n%s\n%s\n%s", seed, outcomes[0], outcomes[1], w)
		}
	}
}

// checkGroups fails when an edition has no work or a work no edition, or when
// an ignored pair shares a work that no manual link put it in.
func checkGroups(t *testing.T, seed uint64, w world, l *memoryLibrary) {
	t.Helper()
	for _, e := range l.editions {
		if e.workID == "" || !slices.ContainsFunc(l.works, func(w *work) bool { return w.id == e.workID }) {
			t.Fatalf("seed %d: edition %s has work %q, which does not exist\n%s", seed, e.id, e.workID, w)
		}
	}
	for _, work := range l.works {
		if len(l.members(work.id)) == 0 {
			t.Fatalf("seed %d: work %s has no editions\n%s", seed, work.id, w)
		}
	}
	for _, p := range w.ignored {
		a, b := l.editions[p[0]], l.editions[p[1]]
		if a.workID == b.workID && a.inLibrary && b.inLibrary && (a.linkSource != linkManual || b.linkSource != linkManual) {
			t.Fatalf("seed %d: editions %d and %d share a work though an admin said they differ\n%s", seed, p[0], p[1], w)
		}
	}
}

// TestDecideSettles through PostgreSQL, for a few of its libraries: the queries
// must find the relations the rules know, from either side.
func TestEnsureWorkSettlesDB(t *testing.T) {
	skipWithoutDatabase(t)
	for seed := range uint64(settleWorldsDB) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			w := randomWorld(seed)
			first, second := settleOnShelf(t, w, 1)
			otherFirst, otherSecond := settleOnShelf(t, w, 2)
			if first != otherFirst || second != otherSecond {
				t.Fatalf("groups differ by order: %q then %q, against %q then %q\n%s", first, second, otherFirst, otherSecond, w)
			}
		})
	}
}
