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
	// held means that its files are away, and later that they arrive only with
	// the second state.
	held, later bool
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
	// refreshed holds other provider IDs for the third state.
	refreshed []worldBook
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
		w.after[i].held = r.IntN(6) == 0
	}
	w.refreshed = slices.Clone(w.after)
	for i := range w.refreshed {
		if b := &w.refreshed[i]; r.IntN(3) == 0 {
			ids(b)
			b.fromFile = false
		}
	}
	for i := range w.books {
		w.books[i].later = r.IntN(5) == 0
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
// it, settles it again, brings back what is away, and returns the groups after
// each.
func settleOnShelf(t *testing.T, w world, order uint64) (outcome string) {
	s := openShelf(t)
	r := rand.New(rand.NewPCG(order, 2))
	ids := make([]string, len(w.books))
	for i, b := range w.books {
		ids[i] = s.add(s.worldBook(i, b))
		if b.later {
			s.exec(`DELETE FROM media_item_libraries WHERE content_id = $1`, ids[i])
		}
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
	outcome = settled()
	for _, pair := range w.manual {
		s.exec(`UPDATE book_editions be SET link_source = 'manual', work_content_id = target.work_content_id FROM book_editions target
			WHERE be.edition_content_id = $1 AND target.edition_content_id = $2`, ids[pair[0]], ids[pair[1]])
	}
	s.exec(`DELETE FROM media_items w USING book_works bw WHERE bw.work_content_id = w.content_id
		AND bw.source_edition_id = ANY($1) AND NOT EXISTS (SELECT 1 FROM book_editions be WHERE be.work_content_id = w.content_id)`, ids)
	for i, b := range w.after {
		s.claims(ids[i], s.worldBook(i, b))
		if b.identified {
			s.exec(`UPDATE media_items SET identity_chosen_at = now() WHERE content_id = $1`, ids[i])
		}
		switch {
		case b.held:
			s.exec(`DELETE FROM media_item_libraries WHERE content_id = $1`, ids[i])
		case w.books[i].later:
			s.exec(`UPDATE media_items SET created_at = now() WHERE content_id = $1`, ids[i])
			s.restore(ids[i])
		}
	}
	outcome += "; " + settled()
	for _, id := range ids {
		s.restore(id)
	}
	return outcome + "; " + settled()
}

// restore puts an edition back into the library.
func (s *shelf) restore(id string) {
	s.t.Helper()
	s.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, id, s.library)
}

// memoryLibrary is a library that load reads and decide changes without a
// database.
type memoryLibrary struct {
	editions           []*edition
	works              []*work
	confirmed, ignored []pair
	now                time.Time
	// state holds, for each work, the works whose favorites and ratings it has
	// taken over.
	state map[*work][]*work
	// placed holds the editions that the last call for them put in a group, since
	// the last change. Any other one just follows its work.
	placed map[*edition]bool
	// awaited holds the new editions that name the ID of a book whose files are
	// all away, with that book, until they are in it.
	awaited   map[*edition]*work
	refreshed bool // by its providers alone, since it last settled
}

func (l *memoryLibrary) tick() time.Time {
	l.now = l.now.Add(time.Minute)
	return l.now
}

func newMemoryLibrary(w world) *memoryLibrary {
	l := &memoryLibrary{now: time.Unix(0, 0), state: map[*work][]*work{}, placed: map[*edition]bool{}, awaited: map[*edition]*work{}}
	for i, b := range w.books {
		e := &edition{
			id: fmt.Sprintf("e%d", i), kind: b.kind, title: strings.ToLower(b.title), author: personKey(b.author), series: strings.ToLower(b.series),
			createdAt: l.tick(), inLibrary: !b.later, folder: "/lib/" + b.dir, rootPath: fmt.Sprintf("/lib/%s/%d", b.dir, i), editionIDs: map[string]string{},
		}
		if b.index != 0 {
			e.seriesIndex = new(float64(b.index))
		}
		if b.isbn != 0 {
			e.editionIDs["isbn"] = fmt.Sprint(b.isbn)
		}
		e.claims = b.claims(nil, l.tick())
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

// claims returns the work IDs of the book. One that was there before keeps its
// time.
func (b worldBook) claims(before []claim, now time.Time) (claims []claim) {
	source := ""
	if b.fromFile {
		source = claimSourceFile
	}
	if b.openLibrary != 0 {
		claims = append(claims, newClaim(contentid.ProviderOpenLibrary, fmt.Sprintf("OL%dW", b.openLibrary), source, now))
	}
	if b.hardcover != 0 {
		claims = append(claims, newClaim(contentid.ProviderHardcover, fmt.Sprint(b.hardcover), source, now))
	}
	for i := range claims {
		for _, old := range before {
			if old.changedAt = now; old == claims[i] {
				claims[i].changedAt = time.Time{}
			}
		}
	}
	return claims
}

// change brings the library to the world's second state.
func (l *memoryLibrary) change(w world) {
	for _, p := range w.manual {
		if to := l.editions[p[1]].workID; to != "" {
			l.editions[p[0]].workID, l.editions[p[0]].linkSource = to, linkManual
		}
	}
	l.works = slices.DeleteFunc(l.works, func(w *work) bool { return len(l.members(w.id)) == 0 })
	clear(l.placed)
	for i, b := range w.after {
		e := l.editions[i]
		e.claims, e.inLibrary = b.claims(e.claims, l.tick()), !b.held
		if b.identified {
			e.identifiedAt = l.tick()
		}
		if w.books[i].later {
			e.createdAt = l.tick()
		}
	}
}

// restore brings back every file that was away.
func (l *memoryLibrary) restore() {
	l.refreshed = false
	clear(l.placed)
	for _, e := range l.editions {
		e.inLibrary = true
	}
}

// refresh gives editions other provider IDs, and nothing else.
func (l *memoryLibrary) refresh(w world) {
	l.refreshed = true
	clear(l.placed)
	for i, b := range w.refreshed {
		if !w.after[i].fromFile {
			l.editions[i].claims = b.claims(l.editions[i].claims, l.tick())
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
	if !st.editions[id].active() {
		return
	}
	groups := st.decide()
	for _, e := range st.editions {
		l.placed[e] = false
	}
	for _, g := range groups {
		for _, e := range g.editions {
			l.placed[e] = true
		}
	}
	now := l.tick()
	move := func(from, to string) {
		for _, e := range l.editions {
			if e.workID == from {
				e.workID = to
			}
		}
	}
	for _, g := range groups {
		for _, e := range g.editions {
			if g.work == nil || e.workID != g.work.id {
				e.linkedAt = now
			}
		}
	}
	for _, g := range groups {
		for _, from := range g.dissolve {
			for _, e := range l.editionsByID(l.members(from.id)) {
				e.linkedAt = now
			}
			move(from.id, g.work.id)
			l.state[g.work] = append(append(l.state[g.work], from), l.state[from]...)
			l.works = slices.DeleteFunc(l.works, func(w *work) bool { return w.id == from.id })
		}
	}
	for _, g := range st.renames {
		move(g.work.id, g.rename)
		g.work.id = g.rename
	}
	for _, g := range groups {
		if g.rename != "" || g.weighed {
			g.work.anchoredAt = l.tick()
		}
	}
	for _, g := range groups {
		if g.work == nil {
			g.work = &work{id: "made-" + g.editions[0].id, createdAt: g.editions[0].createdAt, anchoredAt: l.tick()}
			if g.newID != "" {
				g.work.id = g.newID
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
				e.author != "" && e.author == o.author && (e.title == o.title && !differentPositions(e.seriesIndex, o.seriesIndex) ||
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
	arrives := func(b *worldBook) { b.later = true }
	away := func(openLibrary int) func(*worldBook) {
		return func(b *worldBook) { b.openLibrary, b.held = openLibrary, true }
	}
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
			name:   "an edition names the ID of a book that an admin linked another to",
			before: []worldBook{road("One", work(1, 0)), road("Two", work(0, 0))},
			after:  []worldBook{road("One", work(2, 0)), road("Two", work(1, 0))},
			manual: [][2]int{{0, 0}},
			groups: "0 0", works: []string{"book-ol-1", "book-ol-1"},
		},
		{
			name:   "a refresh corrects the earlier of two editions",
			before: []worldBook{road("One", work(1, 0)), road("Two", work(1, 0))},
			after:  []worldBook{road("One", work(2, 0)), road("Two", work(1, 0))},
			groups: "0 1", works: []string{"book-ol-2", "book-ol-1"},
		},
		{
			name:   "a new file replaces one that is away",
			before: []worldBook{road("One", work(1, 0)), road("Two", arrives)},
			after:  []worldBook{road("One", away(1)), road("Two", work(1, 0))},
			groups: "0 0", works: []string{"book-ol-1", "book-ol-1"},
		},
		{
			name:   "a new file has only the title of one that is away",
			before: []worldBook{road("One", work(1, 0)), road("One", arrives)},
			after:  []worldBook{road("One", away(1)), road("One", work(0, 0))},
			groups: "0 1", works: []string{"book-ol-1", ""},
		},
		{
			name:   "a book with one file left is not taken from it by a new file",
			before: []worldBook{road("One", work(1, 0)), road("One", work(0, 0)), road("Two", arrives)},
			after:  []worldBook{road("One", away(1)), road("One", work(0, 0)), road("Two", work(1, 0))},
			groups: "0 0 2", works: []string{"book-ol-1", "book-ol-1", ""},
		},
		{
			name:   "a new file names an ID that the one away got meanwhile",
			before: []worldBook{road("One", work(1, 0)), road("Two", arrives)},
			after:  []worldBook{road("One", away(3)), road("Two", work(3, 0))},
			groups: "0 1", works: []string{"book-ol-1", "book-ol-3"},
		},
		{
			name:   "a file moves one of two editions to another book",
			before: []worldBook{road("One", work(1, 0)), road("Two", work(1, 0)), road("Three", work(2, 0))},
			after:  []worldBook{road("One", func(b *worldBook) { b.openLibrary, b.fromFile = 2, true }), road("Two", work(0, 0)), road("Three", work(2, 0))},
			groups: "0 1 0", works: []string{"book-ol-2", "book-ol-1", "book-ol-2"},
		},
		{
			name:   "a book keeps its editions while the one linked by hand is away",
			before: []worldBook{road("One", work(0, 0)), road("One", work(0, 0))},
			after:  []worldBook{road("One", away(0)), road("One", work(0, 0))},
			manual: [][2]int{{0, 0}},
			groups: "0 0",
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
				l.ensure(t, l.editions[len(l.editions)-1].id)
			}
			got := l.workIDs()
			if groupsOf(got) != tt.groups {
				t.Fatalf("groups = %q, want %q", groupsOf(got), tt.groups)
			}
			for i, want := range tt.works {
				if want != "" && got[i] != want {
					t.Errorf("work of book %d = %s, want %s", i, got[i], want)
				}
			}
		})
	}
}

// Whatever a library holds, processing its editions in any order must reach
// one grouping and stay there, and no call may give a work to editions it never
// had. Each random library is settled, changed the way scans, refreshes and an
// admin change one, then refreshed by its providers alone, and at last gets back
// every file that was away. It settles after each of these.
func TestDecideSettles(t *testing.T) {
	const shards = 8
	for shard := range uint64(shards) {
		t.Run(fmt.Sprint(shard), func(t *testing.T) {
			t.Parallel()
			for seed := shard; seed < settleWorlds; seed += shards {
				checkWorld(t, seed)
			}
		})
	}
	// Some from further on: a work gives way to one whose editions went to several
	// books, and the one that can be merged does so first; a work takes the ID that
	// another gives up; and a local work takes in one with a catalog ID while an
	// older book names that ID, or while a book of that catalog is away.
	for _, seed := range []uint64{4115, 20088237, 8919, 22349, 20058080} {
		checkWorld(t, seed)
	}
}

func checkWorld(t *testing.T, seed uint64) {
	t.Helper()
	w := randomWorld(seed)
	var outcomes [2]string
	for order := range outcomes {
		l := newMemoryLibrary(w)
		r := rand.New(rand.NewPCG(uint64(order), 2))
		fail := func(problem string) {
			t.Helper()
			t.Fatalf("seed %d, order %d: %s\n%s", seed, order, problem, w)
		}
		ensure := func(i int) {
			before := l.snapshot()
			l.ensure(t, l.editions[i].id)
			if problem := l.checkStep(before); problem != "" {
				fail(problem)
			}
		}
		for _, step := range []func(){func() {}, func() { l.change(w) }, func() { l.refresh(w) }, l.restore} {
			step()
			settled, passes := settle(r, len(l.editions), ensure, l.workIDs)
			if !settled {
				fail(fmt.Sprintf("still changing after %d passes: %q", passes, l.workIDs()))
			}
			if problem := l.checkGroups(); problem != "" {
				fail(problem)
			}
			outcomes[order] += groupsOf(l.workIDs()) + "; "
		}
	}
	if outcomes[0] != outcomes[1] {
		t.Fatalf("seed %d: two orders differ: %s and %s\n%s", seed, outcomes[0], outcomes[1], w)
	}
}

// snapshot is what checkStep compares after one call.
type snapshot struct {
	members  map[*work][]*edition
	ids      map[*work]string
	manual   map[*edition]*work
	unlinked []*edition // in a library
}

func (s snapshot) together(a, b *edition) bool {
	for _, members := range s.members {
		if slices.Contains(members, a) {
			return slices.Contains(members, b)
		}
	}
	return false
}

func (l *memoryLibrary) workOf(e *edition) *work {
	for _, w := range l.works {
		if w.id == e.workID {
			return w
		}
	}
	return nil
}

func (l *memoryLibrary) snapshot() snapshot {
	s := snapshot{members: map[*work][]*edition{}, ids: map[*work]string{}, manual: map[*edition]*work{}}
	for _, w := range l.works {
		s.ids[w] = w.id
	}
	for _, e := range l.editions {
		if w := l.workOf(e); w != nil {
			s.members[w] = append(s.members[w], e)
			if e.linkSource == linkManual {
				s.manual[e] = w
			}
		} else if e.inLibrary {
			s.unlinked = append(s.unlinked, e)
		}
	}
	return s
}

// hadNoPlace reports whether no book could have kept a work that is gone: its
// editions went to several books, and each of those keeps a work that is linked
// there by hand or was in the same position.
func (l *memoryLibrary) hadNoPlace(before snapshot, gone *work) bool {
	seen := make(map[*work]bool)
	var stuck func(w *work) bool
	stuck = func(w *work) bool {
		books := make(map[*work]bool)
		for _, e := range before.members[w] {
			books[l.workOf(e)] = true
		}
		if len(books) < 2 {
			return false
		}
		for to := range books {
			if seen[to] || l.byHand(to) {
				continue
			}
			if seen[to] = true; !stuck(to) {
				return false
			}
		}
		return true
	}
	return stuck(gone)
}

// leftNamer returns an edition of w that names its catalog ID and lost it to
// editions that do not. An edition linked by hand may take a namer away, and so
// may a book that has one, or a catalog ID, or no other place to go.
func (l *memoryLibrary) leftNamer(before snapshot, w *work) (left *edition) {
	for _, e := range before.members[w] {
		if !e.inLibrary || !e.names(before.ids[w]) {
			continue
		}
		to := l.workOf(e)
		if to == w {
			return nil
		}
		if !l.outranks(before, to) && !l.onlyPlace(before, to) {
			left = e
		}
	}
	if l.byHand(w) {
		return nil
	}
	return left
}

// onlyPlace reports whether a work could go to no book but the one it is in:
// the others that its editions went to keep one that is linked there by hand,
// or whose own editions went to several.
func (l *memoryLibrary) onlyPlace(before snapshot, w *work) bool {
	return !slices.ContainsFunc(before.members[w], func(e *edition) bool {
		to := l.workOf(e)
		return to != w && !l.byHand(to) &&
			!slices.ContainsFunc(before.members[to], func(o *edition) bool { return l.workOf(o) != to })
	})
}

// missedOffline returns the work that a new edition names and did not join,
// though none of that work's own files are there. An admin's word about two of
// the editions, or another book with a catalog ID, may keep it away.
func (l *memoryLibrary) missedOffline(before snapshot, e *edition) *work {
	to := l.workOf(e)
	if to == nil || l.outranks(before, to) {
		return nil
	}
	for w, members := range before.members {
		if w != to && slices.ContainsFunc(members, func(m *edition) bool { return l.workOf(m) == to }) && !e.names(before.ids[w]) && l.outranks(before, w) {
			return nil
		}
	}
	for w, members := range before.members {
		now := l.current(w)
		moved := now == w && w.id != before.ids[w] // by an Identify, say
		if !e.names(before.ids[w]) || to == now || moved || slices.ContainsFunc(members, func(m *edition) bool { return m.inLibrary }) {
			continue
		}
		if !slices.ContainsFunc(l.members(now.id), func(a string) bool {
			return slices.ContainsFunc(l.members(to.id), func(b string) bool { return slices.Contains(l.ignored, pairOf(a, b)) }) ||
				slices.ContainsFunc(members, func(m *edition) bool { return slices.Contains(l.confirmed, pairOf(a, m.id)) })
		}) {
			return w
		}
	}
	return nil
}

// current returns the work, or the one it was merged into.
func (l *memoryLibrary) current(w *work) *work {
	for _, other := range l.works {
		if slices.Contains(l.state[other], w) {
			return other
		}
	}
	return w
}

// outranks reports whether a work is one that a book keeps before others: it
// has an edition linked by hand, or had a catalog ID.
func (l *memoryLibrary) outranks(before snapshot, w *work) bool {
	return l.byHand(w) || contentid.IsProviderAnchored(before.ids[w])
}

// hadToStay reports whether a work had no place but the book it is in, though
// its editions went to several: each of the others keeps a work that is linked
// there by hand or has a catalog ID too.
func (l *memoryLibrary) hadToStay(before snapshot, w *work) bool {
	moved := false
	for _, e := range before.members[w] {
		to := l.workOf(e)
		if to != w && !l.outranks(before, to) {
			return false
		}
		moved = moved || to != w
	}
	return moved
}

func (l *memoryLibrary) byHand(w *work) bool {
	return slices.ContainsFunc(l.editions, func(e *edition) bool { return l.workOf(e) == w && e.linkSource == linkManual })
}

// checkStep returns what one call did wrong to the works: a settled result can
// still have given a book's favorites to another one.
func (l *memoryLibrary) checkStep(before snapshot) string {
	for w, members := range before.members {
		id := before.ids[w]
		in := func(to *work, members []*edition) int {
			n := 0
			for _, e := range members {
				if l.workOf(e) == to {
					n++
				}
			}
			return n
		}
		provider, _, anchored := contentid.ProviderAnchor(id)
		if slices.Contains(l.works, w) {
			if in(w, members) == 0 {
				return fmt.Sprintf("work %s (now %s) kept none of its editions", id, w.id)
			}
			if l.refreshed && anchored && w.id != id {
				return fmt.Sprintf("a refresh changed work %s to %s", id, w.id)
			}
			if e := l.leftNamer(before, w); e != nil {
				return fmt.Sprintf("work %s left edition %s, which names its ID, for others that do not", id, e.id)
			}
			continue
		}
		if l.hadNoPlace(before, w) {
			continue
		}
		to := l.workOf(members[0])
		if to == nil || in(to, members) != len(members) {
			return fmt.Sprintf("the editions of work %s went to several works, and it is gone", id)
		}
		if !slices.Contains(l.state[to], w) {
			return fmt.Sprintf("work %s is gone, and %s has its editions but not its state", id, to.id)
		}
		other, _, _ := contentid.ProviderAnchor(to.id)
		byAdmin := slices.ContainsFunc(l.confirmed, func(p pair) bool {
			in := l.editionsByID(p[:])
			return l.workOf(in[0]) == to && l.workOf(in[1]) == to && !before.together(in[0], in[1])
		})
		if l.refreshed && anchored && other == provider && to.id != id && !byAdmin && !l.hadToStay(before, to) {
			return fmt.Sprintf("a refresh merged work %s into %s", id, to.id)
		}
	}
	for _, e := range before.unlinked {
		if w := l.missedOffline(before, e); w != nil {
			l.awaited[e] = w // the next call may bring it there
		}
	}
	for w, members := range before.members {
		// A book that was away joined others just now.
		now := l.members(l.current(w).id)
		if slices.ContainsFunc(members, (*edition).active) || !slices.ContainsFunc(l.editionsByID(now), (*edition).active) {
			continue
		}
		for _, m := range members {
			for _, id := range now {
				if slices.Contains(l.ignored, pairOf(m.id, id)) && !slices.ContainsFunc(members, func(o *edition) bool { return o.id == id }) {
					return fmt.Sprintf("edition %s was away and joined %s, though an admin said they differ", m.id, id)
				}
			}
		}
	}
	for e, w := range before.manual {
		if l.workOf(e) != w || e.linkSource != linkManual {
			return fmt.Sprintf("edition %s was linked by hand to %s and is now in %s", e.id, before.ids[w], e.workID)
		}
	}
	for i, e := range l.editions {
		if e.inLibrary && l.workOf(e) == nil {
			// Every edition gets one once it was processed; settling checks that.
			continue
		}
		for _, o := range l.editions[:i] {
			if e.workID != "" && e.workID == o.workID && slices.Contains(l.ignored, pairOf(e.id, o.id)) &&
				(e.linkSource != linkManual || o.linkSource != linkManual) && l.placed[e] && l.placed[o] {
				return fmt.Sprintf("editions %s and %s share a work though an admin said they differ", o.id, e.id)
			}
		}
	}
	return ""
}

// checkGroups returns what is wrong with a settled library: an edition without
// a work, a work without editions, or a new file apart from the book that it
// replaces a file of.
func (l *memoryLibrary) checkGroups() string {
	for e, w := range l.awaited {
		if l.workOf(e) != l.current(w) {
			return fmt.Sprintf("edition %s names work %s, whose editions were all offline, and is in %s", e.id, l.current(w).id, e.workID)
		}
	}
	clear(l.awaited)
	for _, e := range l.editions {
		if e.inLibrary && l.workOf(e) == nil {
			return fmt.Sprintf("edition %s has work %q, which does not exist", e.id, e.workID)
		}
	}
	for _, w := range l.works {
		if len(l.members(w.id)) == 0 {
			return fmt.Sprintf("work %s has no editions", w.id)
		}
	}
	return ""
}

// TestDecideSettles through PostgreSQL, for a few of its libraries: the queries
// must find the relations the rules know, from either side.
func TestEnsureWorkSettlesDB(t *testing.T) {
	skipWithoutDatabase(t)
	for seed := range uint64(settleWorldsDB) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			w := randomWorld(seed)
			if a, b := settleOnShelf(t, w, 1), settleOnShelf(t, w, 2); a != b {
				t.Fatalf("groups differ by order: %q and %q\n%s", a, b, w)
			}
		})
	}
}
