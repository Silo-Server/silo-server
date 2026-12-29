package bookworks

import (
	"cmp"
	"context"
	"fmt"
	"maps"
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
	// held means that it is in no library, and later that its files arrive only
	// with the second state.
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
	// oneISBN means that every book carries the same ISBN, as the volumes of a
	// box set often do.
	oneISBN bool
	// real holds the number of the real book that each one is, if that is known.
	real []int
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
			title:  pick(r, "Roads", "Roads", "Roads Part 1", "Roads Part 2", "Roads Trilogy", "Roads 1-3", "Harbor", "Harbor", "Lanterns"),
			author: pick(r, "Ada Marsh", "Ada Marsh", "Ada Marsh", "Ben Ford", ""),
			dir:    pick(r, "a", "a/audio", "b", "b", "c", "c/audio", "d", "e", "f"),
		}
		if r.IntN(2) == 0 {
			b.series, b.index = "Roads", pick(r, 0, 1, 1, 2)
		}
		ids(&b)
		b.isbn = pick(r, 0, 0, 0, 1, 2)
		w.books = append(w.books, b)
	}
	if w.oneISBN = r.IntN(4) == 0; w.oneISBN {
		for i := range w.books {
			w.books[i].isbn = 1
		}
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
	}
	// No scan and no Identify reaches one that is in no library.
	for i := range w.after {
		if r.IntN(4) == 0 {
			w.after[i] = w.books[i]
			w.after[i].held = true
		}
	}
	w.refreshed = slices.Clone(w.after)
	for i := range w.refreshed {
		if b := &w.refreshed[i]; r.IntN(3) == 0 {
			ids(b)
			b.fromFile = false
		}
	}
	for i := range w.books {
		w.books[i].later = !w.after[i].held && r.IntN(5) == 0
	}
	return w
}

// plain returns the same library without its contradictions: whatever its files
// and providers say comes from one list of real books, and a provider only adds
// IDs. A title stands for a real book, and another author for another spelling
// of its title. The books share folders, and two of a series can have the same
// position, since sources number a series differently.
func (w world) plain() world {
	var real []string
	number := func(b worldBook) int {
		if !slices.Contains(real, b.title) {
			real = append(real, b.title)
		}
		return slices.Index(real, b.title) + 1
	}
	p := world{books: slices.Clone(w.books), after: slices.Clone(w.after), refreshed: slices.Clone(w.refreshed)}
	byAdmin := make(map[int]bool)
	for i, b := range w.books {
		n := number(b)
		p.real = append(p.real, n)
		if b.index != 0 {
			b.index = 1 + n%2
		}
		if b.isbn != 0 {
			b.isbn = n
		}
		if w.oneISBN {
			// Only a position tells the books apart that are named after the series.
			if b.isbn = 1; strings.HasPrefix(b.title, "Roads") {
				b.series, b.index = "Roads", n
			}
		}
		if b.author == "Ben Ford" {
			b.author, b.title = "Ada Marsh", b.title+" Special"
		}
		openLibrary, hardcover := 0, 0
		for _, state := range [][]worldBook{p.books, p.after, p.refreshed} {
			if state[i].openLibrary != 0 {
				openLibrary = n
			}
			if state[i].hardcover != 0 {
				hardcover = n
			}
			now := &state[i]
			now.title, now.author, now.series, now.index, now.isbn, now.dir = b.title, b.author, b.series, b.index, b.isbn, b.dir
			now.openLibrary, now.hardcover = openLibrary, hardcover
		}
	}
	same := func(pair [2]int) bool { return number(w.books[pair[0]]) == number(w.books[pair[1]]) }
	for _, pair := range w.ignored {
		if !same(pair) {
			p.ignored = append(p.ignored, pair)
		}
	}
	// An admin ties each book once: two works with an edition linked by hand stay
	// apart, whatever ties them later.
	once := func(pairs [][2]int) [][2]int {
		return slices.DeleteFunc(slices.Clone(pairs), func(pair [2]int) bool {
			n := number(w.books[pair[0]])
			skip := !same(pair) || byAdmin[n]
			byAdmin[n] = byAdmin[n] || !skip
			return skip
		})
	}
	p.confirmed, p.manual = once(w.confirmed), once(w.manual)
	return p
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
	settlePasses   = 3 // one to settle, or two where few editions are here, and one to see that nothing changes
	settleWorlds   = 1000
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
// it, and settles it again. Then it takes one type away and brings back
// everything, which must change nothing. It returns the groups after each. together
// links the editions in one transaction first, as the grouping job does.
func settleOnShelf(t *testing.T, w world, order uint64, together bool) (outcome string) {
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
		if together {
			if _, err := s.service.ensureOnce(t.Context(), ids...); err != nil {
				t.Fatal(err)
			}
		}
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
	want := works()
	for i, b := range w.books {
		if b.kind == kindEbook {
			s.exec(`DELETE FROM media_item_libraries WHERE content_id = $1`, ids[i])
		}
	}
	settled()
	for _, i := range r.Perm(len(ids)) {
		s.restore(ids[i])
		ensure(i)
	}
	if settled(); !slices.Equal(works(), want) {
		t.Fatalf("files away and back changed %q to %q\n%s", want, works(), w)
	}
	return outcome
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
	state     map[*work][]*work
	refreshed bool // by its providers alone, since it last settled
	// had holds, for each work, the IDs that it and the works merged into it had
	// before that refresh.
	had     map[*work][]string
	missing bool // the files of editions in no library are gone, not hidden
}

func (l *memoryLibrary) tick() time.Time {
	l.now = l.now.Add(time.Minute)
	return l.now
}

// normalizedTitle is the title as the database stores it to compare, but for
// numbers in words.
func normalizedTitle(title string) string { return strings.Join(nameWords(title), " ") }

func newMemoryLibrary(w world) *memoryLibrary {
	l := &memoryLibrary{now: time.Unix(0, 0), state: map[*work][]*work{}}
	for i, b := range w.books {
		e := &edition{
			id: fmt.Sprintf("e%d", i), kind: b.kind, title: normalizedTitle(b.title), written: b.title, author: personKey(b.author), series: strings.ToLower(b.series),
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

// libraryState brings the library to one of a world's states: what happens
// first, and then to each edition.
type libraryState struct {
	start func()
	each  func(i int)
}

func (l *memoryLibrary) states(w world) []libraryState {
	return []libraryState{
		{func() {
			for _, e := range l.editions {
				e.inLibrary = false
			}
		}, func(i int) { l.editions[i].inLibrary = !w.books[i].later }},
		{func() { l.linkByHand(w) }, func(i int) { l.change(w, i) }},
		{l.startRefresh, func(i int) { l.refresh(w, i) }},
		{func() { l.refreshed = false }, func(i int) { l.editions[i].inLibrary = true }},
	}
}

func (l *memoryLibrary) linkByHand(w world) {
	for _, p := range w.manual {
		if to := l.editions[p[1]].workID; to != "" {
			l.editions[p[0]].workID, l.editions[p[0]].linkSource = to, linkManual
		}
	}
	l.works = slices.DeleteFunc(l.works, func(w *work) bool { return len(l.members(w.id)) == 0 })
}

// change brings an edition to the world's second state.
func (l *memoryLibrary) change(w world, i int) {
	b, e := w.after[i], l.editions[i]
	e.claims, e.inLibrary = b.claims(e.claims, l.tick()), !b.held
	if b.identified {
		e.identifiedAt = l.tick()
	}
	if w.books[i].later {
		e.createdAt = l.tick()
	}
}

// loseFiles makes the files of editions in no library missing in half of the
// cases, unless that says something about a folder: a missing one beside another
// of its type has been replaced.
func (l *memoryLibrary) loseFiles(r *rand.Rand) {
	l.missing = r.IntN(2) == 0 && !slices.ContainsFunc(l.editions, func(e *edition) bool {
		return !e.inLibrary && slices.ContainsFunc(l.editions, func(o *edition) bool {
			return o != e && o.kind == e.kind && slices.ContainsFunc(l.editions, func(at *edition) bool {
				return strings.HasPrefix(e.folder+"/", at.folder+"/") && strings.HasPrefix(o.folder+"/", at.folder+"/")
			})
		})
	})
}

// startRefresh begins a refresh, which gives editions other provider IDs, and
// nothing else.
func (l *memoryLibrary) startRefresh() {
	l.refreshed, l.had = true, make(map[*work][]string)
	for _, w := range l.works {
		l.had[w] = []string{w.id}
	}
}

func (l *memoryLibrary) refresh(w world, i int) {
	if !w.after[i].fromFile {
		l.editions[i].claims = w.refreshed[i].claims(l.editions[i].claims, l.tick())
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

// ensure does what one transaction of ensureOnce does for the editions.
func (l *memoryLibrary) ensure(t *testing.T, ids ...string) {
	t.Helper()
	ids = slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return !l.editionsByID([]string{id})[0].inLibrary })
	if len(ids) == 0 {
		return
	}
	st, err := load(t.Context(), memoryReader{l}, ids...)
	if err != nil {
		t.Fatal(err)
	}
	groups := st.decide()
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
			g.work = &work{createdAt: g.editions[0].createdAt, anchoredAt: l.tick()}
			g.work.id = fmt.Sprintf("made-%d", g.work.anchoredAt.Unix())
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
	found := r.editionsByID(ids)
	for _, e := range found {
		e.missing = r.missing && !e.inLibrary
	}
	return found, nil
}

func (r memoryReader) related(_ context.Context, editions []*edition, workIDs []string) (ids []string, _ error) {
	for _, o := range r.memoryLibrary.editions {
		if slices.ContainsFunc(workIDs, o.names) || slices.ContainsFunc(editions, func(e *edition) bool {
			return slices.ContainsFunc(e.claims, func(c claim) bool { return o.names(c.contentID) }) ||
				e.editionIDs["isbn"] != "" && e.editionIDs["isbn"] == o.editionIDs["isbn"] && !tellsApart(ruleEditionID, e, o) ||
				e.author != "" && e.author == o.author && (e.title == o.title && !differentPositions(e.seriesIndex, o.seriesIndex) ||
					e.series != "" && e.series == o.series && e.seriesIndex != nil && o.seriesIndex != nil && *e.seriesIndex == *o.seriesIndex)
		}) {
			ids = append(ids, o.id)
		}
	}
	return ids, nil
}

func (r memoryReader) folderBooks(_ context.Context, folders []string) (map[string][]folderBook, error) {
	books := make(map[string][]folderBook)
	for _, folder := range folders {
		for _, e := range r.memoryLibrary.editions {
			// "/lib" is the library's root. One without a book that is in no library has
			// not come yet.
			if folder != "/lib" && e.takesPart() && strings.HasPrefix(e.folder+"/", folder+"/") {
				books[folder] = append(books[folder], folderBook{e.id, e.kind, r.missing && !e.inLibrary, e.linkSource == linkFolder})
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
	in := func(dir, kind string) func(*worldBook) {
		return func(b *worldBook) { b.dir, b.kind = dir, kind }
	}
	away := func(openLibrary int) func(*worldBook) {
		return func(b *worldBook) { b.openLibrary, b.held = openLibrary, true }
	}
	tests := []struct {
		name          string
		before, after []worldBook
		manual        [][2]int
		missing       bool // the files of those held back are gone, not hidden
		groups        string
		works         []string // checked where not empty
	}{
		{
			name:   "a book does not join the parts of a recording",
			before: []worldBook{road("Roads", inSeries), road("Roads Part 1", inSeries), road("Roads Part 2", inSeries)},
			groups: "0 1 2",
		},
		{
			name:   "sources number a series differently",
			before: []worldBook{road("Harbor", inSeries), road("Lanterns", inSeries), road("Roads", inSeries), road("Roads: Harbor (Book 1)", inSeries)},
			groups: "0 1 2 0",
		},
		{
			name:   "one catalog ID on a set and on a book in it",
			before: []worldBook{road("Harbor", work(1, 0)), road("Harbor 1-3", work(1, 0)), road("Harbor (Unabridged)", work(1, 0))},
			groups: "0 1 0", works: []string{"book-ol-1", "", "book-ol-1"},
		},
		{
			name: "a folder holds two volumes",
			before: []worldBook{
				road("Roads Volume 1", in("Roads", kindAudiobook)), road("Roads Volume 2", in("Roads", kindEbook)),
				road("Harbor", func(b *worldBook) { b.dir, b.series, b.index = "Harbor", "Coast", 1 }),
				road("Harbor Tides", func(b *worldBook) { b.dir, b.kind, b.series, b.index = "Harbor", kindEbook, "Coast", 2 }),
			},
			groups: "0 1 2 3",
		},
		{
			name: "a folder of new files",
			before: []worldBook{
				road("Harbor", in("new", kindAudiobook)), road("Lanterns", in("new", kindEbook)),
				road("Harbor", func(b *worldBook) { b.author, b.dir = "Ben Ford", "more" }),
				road("Harbor Tides", func(b *worldBook) { b.author, b.dir, b.kind = "Cleo Hart", "more", kindEbook }),
			},
			groups: "0 1 2 3",
		},
		{
			name: "a file without a title is what its folder says",
			before: []worldBook{
				road("Harbor", in("Harbor", kindAudiobook)), road("book", in("Harbor", kindEbook)),
				road("Lanterns", in("new", kindAudiobook)), road("scan 01", in("new", kindEbook)),
			},
			groups: "0 0 2 3",
		},
		{
			name:   "a folder holds one book",
			before: []worldBook{road("Harbor", in("Harbor", kindAudiobook)), road("Harbor, Illustrated", in("Harbor", kindEbook))},
			groups: "0 0",
		},
		{
			// Only the third is processed when it comes.
			name: "a third book comes to a folder that tied two",
			before: []worldBook{
				road("Harbor", in("Harbor", kindAudiobook)), road("Harbor, Illustrated", in("Harbor", kindEbook)),
				road("Lanterns", func(b *worldBook) { b.dir, b.kind, b.later = "Harbor", kindEbook, true }),
			},
			after: []worldBook{
				road("Harbor", in("Harbor", kindAudiobook)), road("Harbor, Illustrated", in("Harbor", kindEbook)), road("Lanterns", in("Harbor", kindEbook)),
			},
			groups: "0 1 2",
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
			name:   "a refresh ties two works of one catalog to a third",
			before: []worldBook{road("One", work(0, 1)), road("Two", work(0, 2)), road("Three", work(3, 0))},
			after:  []worldBook{road("One", work(0, 1)), road("Two", work(3, 2)), road("Three", work(3, 1))},
			groups: "0 1 0", works: []string{"book-ol-3", "book-hc-2", "book-ol-3"},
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
			name:   "a book takes the ID that another gives up",
			before: []worldBook{road("One", work(0, 0)), road("Two", work(1, 0))},
			after:  []worldBook{road("One", work(1, 0)), road("Two", func(b *worldBook) { b.openLibrary, b.fromFile = 2, true })},
			groups: "0 1", works: []string{"book-ol-1", "book-ol-2"},
		},
		{
			name:   "a book linked by hand takes in one with a catalog ID that no edition names any more",
			before: []worldBook{road("One", work(0, 0)), road("Two", work(1, 0))},
			after:  []worldBook{road("One", work(0, 5)), road("Two", work(0, 5))},
			manual: [][2]int{{0, 0}},
			groups: "0 0", works: []string{"book-ol-1", "book-ol-1"},
		},
		{
			// The first two part. One joins a book linked by hand, and the other joins
			// the third, whose work can go with the fourth.
			name:   "a work goes with its other edition so that another keeps a place",
			before: []worldBook{road("One", work(0, 0)), road("One", work(0, 0)), road("Three", work(1, 0)), road("Four", work(1, 0)), road("Five", work(0, 0))},
			after:  []worldBook{road("One", work(0, 5)), road("One", work(1, 6)), road("Three", work(1, 0)), road("Four", work(0, 0)), road("Five", work(0, 5))},
			manual: [][2]int{{4, 4}},
			groups: "0 1 1 3 0", works: []string{"book-hc-5", "book-hc-6", "book-hc-6", "book-ol-1", "book-hc-5"},
		},
		{
			// The work of the first goes with the last, whose file is there. The work of
			// the second needs that place, and must not take in the fourth's instead.
			name:    "a work gives way rather than two of one catalog are merged",
			before:  []worldBook{road("One", work(3, 0)), road("Two", work(1, 0)), road("Three", work(1, 0)), road("Four", work(2, 0)), road("Five", work(3, 0))},
			after:   []worldBook{road("One", away(3)), road("Two", work(1, 0)), road("Three", work(0, 7)), road("Four", work(2, 7)), road("Five", work(1, 0))},
			missing: true,
			groups:  "0 1 2 2 1", works: []string{"book-ol-3", "book-ol-1", "book-ol-2", "book-ol-2", "book-ol-1"},
		},
		{
			name:   "a new file has the title of one that is away",
			before: []worldBook{road("One", work(0, 0)), road("One", func(b *worldBook) { b.later = true })},
			after:  []worldBook{road("One", away(0)), road("One", work(0, 0))},
			groups: "0 0",
		},
		{
			name:    "a book parts while the edition that names its ID has no file",
			before:  []worldBook{road("One", work(1, 0)), road("Two", work(1, 0))},
			after:   []worldBook{road("One", away(1)), road("Two", work(2, 0))},
			missing: true,
			groups:  "0 1", works: []string{"", "book-ol-1"},
		},
		{
			name:   "a book parts while the edition that names its ID is hidden",
			before: []worldBook{road("One", work(1, 0)), road("Two", work(1, 0))},
			after:  []worldBook{road("One", away(1)), road("Two", work(2, 0))},
			groups: "0 1", works: []string{"book-ol-1", "book-ol-2"},
		},
		{
			// The older second book has the ID of the first, too.
			name:   "a book stays whole when another comes to name its ID",
			before: []worldBook{road("One", work(3, 0)), road("Two", work(0, 2)), road("Three", work(3, 1))},
			after:  []worldBook{road("One", work(3, 0)), road("Two", work(3, 2)), road("Three", work(3, 1))},
			groups: "0 1 0", works: []string{"book-ol-3", "book-hc-2", "book-ol-3"},
		},
		{
			name: "an ID moves an edition out of a book that its title held it in",
			before: []worldBook{
				road("One", work(0, 0)),
				road("One", func(b *worldBook) { b.series, b.index = "Roads", 1 }),
				road("One", func(b *worldBook) { b.series, b.index, b.openLibrary = "Roads", 2, 5 }),
			},
			after:  []worldBook{road("One", work(5, 0)), road("One", work(0, 0)), road("One", work(5, 0))},
			groups: "0 1 0", works: []string{"book-ol-5", "", "book-ol-5"},
		},
		{
			// The first says nothing about its place, so it joins one volume only.
			name: "every volume of a series carries one ISBN",
			before: []worldBook{
				road("Roads", func(b *worldBook) { b.isbn = 1 }),
				road("Roads Harbor", func(b *worldBook) { b.series, b.index, b.isbn = "Roads", 1, 1 }),
				road("Roads Harbor II", func(b *worldBook) { b.series, b.index, b.isbn = "Roads", 2, 1 }),
			},
			groups: "0 0 2",
		},
		{
			name: "a short title joins one of two books with its ISBN that hold it",
			before: []worldBook{
				road("Roads", func(b *worldBook) { b.isbn = 1 }),
				road("Roads Harbor", func(b *worldBook) { b.isbn = 1 }),
				road("Roads Tides", func(b *worldBook) { b.isbn = 1 }),
			},
			groups: "0 0 2",
		},
		{
			name: "one of two authors joins an edition that names none",
			before: []worldBook{
				road("One", func(b *worldBook) { b.author, b.isbn = "", 1 }),
				road("One", func(b *worldBook) { b.isbn = 1 }),
				road("One", func(b *worldBook) { b.author, b.isbn = "Ben Ford", 1 }),
			},
			groups: "0 0 2",
		},
		{
			name:   "a file moves one of two editions to another book",
			before: []worldBook{road("One", work(1, 0)), road("Two", work(1, 0)), road("Three", work(2, 0))},
			after:  []worldBook{road("One", func(b *worldBook) { b.openLibrary, b.fromFile = 2, true }), road("Two", work(0, 0)), road("Three", work(2, 0))},
			groups: "0 1 0", works: []string{"book-ol-2", "book-ol-1", "book-ol-2"},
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
			check := func() {
				t.Helper()
				got := l.workIDs()
				if groupsOf(got) != tt.groups {
					t.Fatalf("groups = %q, want %q", groupsOf(got), tt.groups)
				}
				for i, want := range tt.works {
					if want != "" && got[i] != want {
						t.Errorf("work of book %d = %s, want %s", i, got[i], want)
					}
				}
			}
			// The editions are related, so one of them settles them all, and a second
			// call changes nothing.
			if tt.after != nil {
				l.linkByHand(w)
				for i := range l.editions {
					l.change(w, i)
				}
				l.missing = tt.missing
				l.ensure(t, l.editions[len(l.editions)-1].id)
				check()
				l.ensure(t, l.editions[len(l.editions)-1].id)
			}
			check()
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
}

func checkWorld(t *testing.T, seed uint64) {
	t.Helper()
	w := randomWorld(seed)
	for _, oneByOne := range []bool{false, true} {
		settleWorld(t, seed, w, oneByOne, true)
	}
	// Without contradictions, the order in which files come and change is
	// nothing that anybody can see.
	w = w.plain()
	if a, b := settleWorld(t, seed, w, false, false), settleWorld(t, seed, w, true, false); a != b {
		t.Fatalf("seed %d: groups %s, but %s when files come one by one\n%s", seed, a, b, w)
	}
}

// settleWorld takes a library through the states of a world, with a call for
// each edition as it changes or when all have, and checks every call. It returns
// the groups of each state. With more set, the library grows at the end, and
// that may not part a book that what already ties it still holds together.
func settleWorld(t *testing.T, seed uint64, w world, oneByOne, more bool) (outcome string) {
	t.Helper()
	l := newMemoryLibrary(w)
	r := rand.New(rand.NewPCG(0, 2))
	fail := func(problem string) {
		t.Helper()
		t.Fatalf("seed %d, one by one %v: %s\n%s", seed, oneByOne, problem, w)
	}
	ensure := func(i int) {
		before := l.snapshot()
		if here, all := l.groupFor(t, i, false), l.groupFor(t, i, true); !slices.Equal(here, all) {
			fail(fmt.Sprintf("group %q, but %q with every file there", here, all))
		}
		l.ensure(t, l.editions[i].id)
		if problem := l.checkStep(before); problem != "" {
			fail(problem)
		}
	}
	settled := func() {
		t.Helper()
		if !oneByOne {
			// The grouping job links several in one transaction.
			for some := range slices.Chunk(r.Perm(len(l.editions)), 3) {
				before, ids := l.snapshot(), make([]string, len(some))
				for i, n := range some {
					ids[i] = l.editions[n].id
				}
				l.ensure(t, ids...)
				if problem := l.checkStep(before); problem != "" {
					fail(problem)
				}
			}
		}
		if ok, passes := settle(r, len(l.editions), ensure, l.workIDs); !ok {
			fail(fmt.Sprintf("still changing after %d passes: %q", passes, l.workIDs()))
		}
		if problem := l.checkGroups(); problem != "" {
			fail(problem)
		}
	}
	for _, state := range l.states(w) {
		l.missing = false
		state.start()
		order := r.Perm(len(l.editions))
		if !oneByOne {
			slices.Sort(order)
		}
		for _, i := range order {
			if state.each(i); oneByOne {
				ensure(i)
			}
		}
		l.loseFiles(r)
		settled()
		for i, e := range l.editions {
			for j, o := range l.editions[:i] {
				if w.real != nil && e.workID != "" && e.workID == o.workID && w.real[i] != w.real[j] {
					fail(fmt.Sprintf("editions %s and %s are two real books in one", o.id, e.id))
				}
			}
		}
		outcome += groupsOf(l.workIDs()) + "; "
		if problem := l.comeAndGo(t, r); problem != "" {
			fail(problem)
		}
	}
	if !more {
		return outcome
	}
	for range 3 {
		before, rules := l.snapshot(), l.rules(t)
		i, weakest := l.grow(r)
		together := before.heldTogether(rules, l.rules(t), weakest)
		ensure(i)
		for _, p := range together {
			if in, e := l.editionsByID(p[:]), l.editions[i]; l.workOf(in[0]) != l.workOf(in[1]) {
				fail(fmt.Sprintf("%s came or got %v %v, and parted %s and %s", e.id, e.claims, e.editionIDs, p[0], p[1]))
			}
		}
		settled()
	}
	return outcome
}

// grow adds an edition to the library, or an ID to one that had none of its
// kind. It returns the edition, and the weakest rule whose links this may not
// undo: two different work IDs outweigh a folder, a series and a title.
func (l *memoryLibrary) grow(r *rand.Rand) (i int, weakest rule) {
	i = r.IntN(len(l.editions))
	e := l.editions[i]
	switch r.IntN(3) {
	case 0:
		ids := worldBook{openLibrary: pick(r, 1, 2, 3), hardcover: pick(r, 1, 2)}.claims(nil, l.tick())
		if c := pick(r, ids...); e.claimIn(c.provider).value == "" {
			e.claims = append(e.claims, c)
			return i, ruleEditionID
		}
	case 1:
		if e.editionIDs["isbn"] == "" {
			e.editionIDs["isbn"] = pick(r, "1", "2")
			return i, ruleTitleAuthor
		}
	}
	e = newMemoryLibrary(randomWorld(r.Uint64())).editions[0]
	e.id, e.createdAt, e.inLibrary = fmt.Sprintf("e%d", len(l.editions)), l.tick(), true
	l.editions = append(l.editions, e)
	return len(l.editions) - 1, ruleTitleAuthor
}

// rules returns the strongest rule that holds for each pair of editions.
func (l *memoryLibrary) rules(t *testing.T) map[pair]rule {
	t.Helper()
	rules := make(map[pair]rule)
	for _, e := range l.editions {
		st, err := load(t.Context(), memoryReader{l}, e.id)
		if err != nil {
			t.Fatal(err)
		}
		editions := slices.Collect(maps.Values(st.editions))
		names, _, _ := st.workIDs(editions)
		for _, found := range st.edges(editions, names) {
			p := pairOf(editions[found.a].id, editions[found.b].id)
			if r, ok := rules[p]; !ok || found.rule < r {
				rules[p] = found.rule
			}
		}
	}
	return rules
}

// heldTogether returns the pairs of editions that were in one book and may not
// part when the rules that hold go from before to after: what tied them, directly
// or through others in it, still does. No stronger rule changed, or ties the book
// to an edition outside it. A rule that two of its editions speak against ties
// nothing in it.
func (s snapshot) heldTogether(before, after map[pair]rule, weakest rule) (pairs []pair) {
	for p, r := range after {
		if old, ok := before[p]; !ok || r != old {
			weakest = min(weakest, r, cmp.Or(old, r))
		}
	}
	for p, old := range before {
		if _, ok := after[p]; !ok {
			weakest = min(weakest, old)
		}
	}
	for _, members := range s.members {
		bookOf := make(map[string]string)
		for _, e := range members {
			bookOf[e.id] = e.id
		}
		weakest := weakest
		for p, r := range after {
			if (bookOf[p[0]] == "") != (bookOf[p[1]] == "") {
				weakest = min(weakest, r)
			}
		}
		for p, r := range after {
			a, b := bookOf[p[0]], bookOf[p[1]]
			if old, ok := before[p]; a == "" || b == "" || !ok || r > old || old > weakest || speaksAgainst(members, r) {
				continue
			}
			for id, book := range bookOf {
				if book == b {
					bookOf[id] = a
				}
			}
		}
		for a, book := range bookOf {
			for b, other := range bookOf {
				if a < b && book == other {
					pairs = append(pairs, pair{a, b})
				}
			}
		}
	}
	return pairs
}

// groupFor returns the group that a call for an edition in a library puts it in,
// as the library is or as if every linked edition were in it.
func (l *memoryLibrary) groupFor(t *testing.T, i int, all bool) (ids []string) {
	t.Helper()
	if !l.editions[i].inLibrary {
		return nil
	}
	var away []*edition
	for _, e := range l.editions {
		if all && e.workID != "" && !e.inLibrary {
			e.inLibrary, away = true, append(away, e)
		}
	}
	defer func() {
		for _, e := range away {
			e.inLibrary = false
		}
	}()
	st, err := load(t.Context(), memoryReader{l}, l.editions[i].id)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range st.decide() {
		if slices.Contains(g.editions, l.editions[i]) {
			for _, e := range g.editions {
				ids = append(ids, e.id)
			}
		}
	}
	return ids
}

// comeAndGo takes editions of a settled library away, all of one type or any,
// and brings them back one by one, with calls in between. It returns what that
// changed.
func (l *memoryLibrary) comeAndGo(t *testing.T, r *rand.Rand) string {
	want := l.workIDs()
	process := func() string {
		for _, i := range r.Perm(len(l.editions)) {
			if l.ensure(t, l.editions[i].id); !slices.Equal(l.workIDs(), want) {
				return fmt.Sprintf("a file away or back changed %q to %q", want, l.workIDs())
			}
		}
		return ""
	}
	kind := pick(r, "", kindAudiobook, kindEbook)
	var gone []*edition
	for _, e := range l.editions {
		if e.inLibrary && (e.kind == kind || kind == "" && r.IntN(2) == 0) {
			e.inLibrary, gone = false, append(gone, e)
		}
	}
	l.loseFiles(r)
	problem := process()
	for _, i := range r.Perm(len(gone)) {
		if gone[i].inLibrary = true; problem == "" {
			problem = process()
		}
	}
	return problem
}

// snapshot is what checkStep compares after one call.
type snapshot struct {
	members map[*work][]*edition
	ids     map[*work]string
	manual  map[*edition]*work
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
		}
	}
	return s
}

// hadNoPlace reports whether a work had no place but the one it has, or none if
// it is gone: its editions went to several books, and each other one keeps a
// work that is linked there by hand, was in the same position, or stays before
// it for another reason.
func (l *memoryLibrary) hadNoPlace(before snapshot, w *work, stays func(*work) bool) bool {
	seen := map[*work]bool{w: true}
	var stuck func(w *work) bool
	stuck = func(w *work) bool {
		alone := true
		for _, e := range before.members[w] {
			to := l.workOf(e)
			if alone = alone && to == l.workOf(before.members[w][0]); seen[to] || l.byHand(to) || stays(to) {
				continue
			}
			if seen[to] = true; !stuck(to) {
				return false
			}
		}
		return !alone
	}
	return stuck(w)
}

// lost returns an edition that w should have stayed with, instead of the ones
// that it has now: one that has a file before one whose files are missing, then
// one that names its catalog ID. An edition linked by hand decides alone, and one may be in a book
// that kept a better work, or had no other place to go.
func (l *memoryLibrary) lost(before snapshot, w *work) (lost *edition) {
	class := func(e *edition) (n int) {
		if l.missing && !e.inLibrary {
			n = 2
		}
		if !e.names(before.ids[w]) {
			n++
		}
		return n
	}
	first := slices.MinFunc(before.members[w], func(a, b *edition) int { return class(a) - class(b) })
	for _, e := range before.members[w] {
		if class(e) > class(first) {
			continue
		}
		to := l.workOf(e)
		if to == w || l.byHand(w) {
			return nil
		}
		older := before.ids[to] != "" && !contentid.IsProviderAnchored(before.ids[w]) && !w.createdAt.Before(to.createdAt)
		if !l.byHand(to) && !contentid.IsProviderAnchored(before.ids[to]) && !older && !l.hadNoPlace(before, to, never) {
			lost = e
		}
	}
	return lost
}

func speaksAgainst(members []*edition, r rule) bool {
	return slices.ContainsFunc(members, func(a *edition) bool {
		return slices.ContainsFunc(members, func(b *edition) bool { return tellsApart(r, a, b) })
	})
}

func never(*work) bool { return false }

func (l *memoryLibrary) byHand(w *work) bool {
	return slices.ContainsFunc(l.editions, func(e *edition) bool { return l.workOf(e) == w && e.linkSource == linkManual })
}

// checkStep returns what one call did wrong to the works: a settled result can
// still have given a book's favorites to another one.
func (l *memoryLibrary) checkStep(before snapshot) string {
	for w, members := range before.members {
		id := before.ids[w]
		if slices.Contains(l.works, w) {
			if !slices.ContainsFunc(members, func(e *edition) bool { return l.workOf(e) == w }) {
				return fmt.Sprintf("work %s (now %s) kept none of its editions", id, w.id)
			}
			if l.refreshed && contentid.IsProviderAnchored(id) && w.id != id {
				return fmt.Sprintf("a refresh changed work %s to %s", id, w.id)
			}
			if e := l.lost(before, w); e != nil {
				return fmt.Sprintf("work %s left edition %s for others that have no file or do not name its ID", id, e.id)
			}
			continue
		}
		if l.hadNoPlace(before, w, never) {
			continue
		}
		to := l.workOf(members[0])
		if slices.ContainsFunc(members, func(e *edition) bool { return l.workOf(e) != to }) {
			return fmt.Sprintf("the editions of work %s went to several works, and it is gone", id)
		}
		if !slices.Contains(l.state[to], w) {
			return fmt.Sprintf("work %s is gone, and %s has its editions but not its state", id, to.id)
		}
		byAdmin := slices.ContainsFunc(l.confirmed, func(p pair) bool {
			in := l.editionsByID(p[:])
			return l.workOf(in[0]) == to && l.workOf(in[1]) == to && !before.together(in[0], in[1])
		})
		// Any other place may be one where it would do the same.
		alike := func(o *work) bool {
			ours, _, okA := contentid.ProviderAnchor(before.ids[o])
			theirs, _, okB := contentid.ProviderAnchor(before.ids[to])
			return okA && okB && ours == theirs
		}
		if !l.refreshed || byAdmin || l.hadNoPlace(before, to, alike) {
			continue
		}
		names := func(w *work, id string) bool {
			return slices.ContainsFunc(before.members[w], func(e *edition) bool { return e.names(id) && l.workOf(e) == to })
		}
		for _, a := range l.had[w] {
			for _, b := range l.had[to] {
				ours, _, okA := contentid.ProviderAnchor(a)
				theirs, _, okB := contentid.ProviderAnchor(b)
				if !okA || !okB || ours != theirs || a == b {
					continue
				}
				// An ID from before counts while an edition names it, unless one of the
				// other book names it too.
				if a == before.ids[w] && b == before.ids[to] ||
					(a == before.ids[w] || names(w, a)) && (b == before.ids[to] || names(to, b)) && !names(w, b) && !names(to, a) {
					return fmt.Sprintf("a refresh merged work %s into %s", a, b)
				}
			}
		}
		l.had[to] = append(l.had[to], l.had[w]...)
	}
	for e, w := range before.manual {
		if l.workOf(e) != w || e.linkSource != linkManual {
			return fmt.Sprintf("edition %s was linked by hand to %s and is now in %s", e.id, before.ids[w], e.workID)
		}
	}
	for _, p := range l.ignored {
		in := l.editionsByID(p[:])
		if to := l.workOf(in[0]); to != nil && to == l.workOf(in[1]) && !before.together(in[0], in[1]) {
			return fmt.Sprintf("editions %s and %s were brought together though an admin said they differ", p[0], p[1])
		}
	}
	return ""
}

// checkGroups returns what is wrong with a settled library: an edition without
// a work, a work without editions, two that an admin said differ together, or a
// set or part together with a whole book that no admin put there.
func (l *memoryLibrary) checkGroups() string {
	for i, e := range l.editions {
		for _, o := range l.editions[:i] {
			w := l.workOf(e)
			if w != nil && w == l.workOf(o) && differentKinds(e, o) && !l.byHand(w) && len(l.confirmed) == 0 {
				return fmt.Sprintf("editions %s and %s share a work, and one is a set or a part", o.id, e.id)
			}
		}
	}
	for _, p := range l.ignored {
		in := l.editionsByID(p[:])
		if to := l.workOf(in[0]); to != nil && to == l.workOf(in[1]) && (in[0].inLibrary || in[1].inLibrary) &&
			(in[0].linkSource != linkManual || in[1].linkSource != linkManual) {
			return fmt.Sprintf("editions %s and %s share a work though an admin said they differ", p[0], p[1])
		}
	}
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
			settleOnShelf(t, w, 1, true)
			w = w.plain()
			if a, b := settleOnShelf(t, w, 1, false), settleOnShelf(t, w, 2, true); a != b {
				t.Fatalf("groups differ by order: %q and %q\n%s", a, b, w)
			}
		})
	}
}
