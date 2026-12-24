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
	// state holds, for each work, the works whose favorites and ratings it has
	// taken over.
	state map[*work][]*work
	// settledOnce holds the editions processed since the last change: before
	// that, a decision may not have been applied yet.
	settledOnce map[*edition]bool
	refreshed   bool // by its providers alone, since it last settled
}

func (l *memoryLibrary) tick() time.Time {
	l.now = l.now.Add(time.Minute)
	return l.now
}

func newMemoryLibrary(w world) *memoryLibrary {
	l := &memoryLibrary{now: time.Unix(0, 0), state: map[*work][]*work{}, settledOnce: map[*edition]bool{}}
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
		l.editions[p[0]].workID, l.editions[p[0]].linkSource = l.editions[p[1]].workID, linkManual
	}
	l.works = slices.DeleteFunc(l.works, func(w *work) bool { return len(l.members(w.id)) == 0 })
	clear(l.settledOnce)
	for i, b := range w.after {
		e := l.editions[i]
		e.claims, e.inLibrary = b.claims(e.claims, l.tick()), !b.held
		if b.identified {
			e.identifiedAt = l.tick()
		}
	}
}

// refresh gives editions other provider IDs, and nothing else.
func (l *memoryLibrary) refresh(w world) {
	l.refreshed = true
	clear(l.settledOnce)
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
	if !st.editions[id].takesPart() {
		return
	}
	groups := st.decide()
	for _, g := range groups {
		for _, e := range g.editions {
			l.settledOnce[e] = true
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
// one grouping and stay there, and no call may give a work to editions it never
// had. Each random library is settled, changed the way refreshes and an admin
// change one, settled again, and at last refreshed by its providers alone.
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
	// books, a local work takes in one with a catalog ID, also while an older book
	// names that ID, and a work takes the ID that another gives up.
	for _, seed := range []uint64{4807, 13198, 338998, 22208} {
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
		for _, step := range []func(){func() {}, func() { l.change(w) }, func() { l.refresh(w) }} {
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
	members map[*work][]*edition
	ids     map[*work]string
	manual  map[*edition]*work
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
	s := snapshot{map[*work][]*edition{}, map[*work]string{}, map[*edition]*work{}}
	for _, w := range l.works {
		s.ids[w] = w.id
	}
	for _, e := range l.editions {
		if w := l.workOf(e); w != nil {
			s.members[w] = append(s.members[w], e)
			if e.linkSource == linkManual {
				s.manual[e] = w
			}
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

// hadToStay reports whether a work had no place but the book it is in, though
// its editions went to several: each of the others keeps a work that is linked
// there by hand or has a catalog ID too.
func (l *memoryLibrary) hadToStay(before snapshot, w *work) bool {
	moved := false
	for _, e := range before.members[w] {
		to := l.workOf(e)
		if to != w && !l.byHand(to) && !contentid.IsProviderAnchored(before.ids[to]) {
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
		if l.refreshed && anchored && other == provider && to.id != id && !l.hadToStay(before, to) {
			return fmt.Sprintf("a refresh merged work %s into %s", id, to.id)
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
				(e.linkSource != linkManual || o.linkSource != linkManual) && l.settledOnce[e] && l.settledOnce[o] {
				return fmt.Sprintf("editions %s and %s share a work though an admin said they differ", o.id, e.id)
			}
		}
	}
	return ""
}

// checkGroups returns what is wrong with a settled library: an edition without
// a work, or a work without editions.
func (l *memoryLibrary) checkGroups() string {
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
			first, second := settleOnShelf(t, w, 1)
			otherFirst, otherSecond := settleOnShelf(t, w, 2)
			if first != otherFirst || second != otherSecond {
				t.Fatalf("groups differ by order: %q then %q, against %q then %q\n%s", first, second, otherFirst, otherSecond, w)
			}
		})
	}
}
