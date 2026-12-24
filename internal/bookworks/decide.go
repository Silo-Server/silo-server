package bookworks

import (
	"cmp"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/contentid"
)

// rule is the reason two editions are one book. Smaller is stronger, and the
// first that applies wins.
type rule int

const (
	ruleManual rule = iota + 1
	ruleWorkID
	ruleEditionID
	ruleFolder
	ruleSeries
	ruleTitleAuthor
	ruleSingle
)

const linkManual = "manual"

// link returns the link_source and confidence stored for a link made by r.
// The confidence only orders links for a reader; nothing decides on it.
func (r rule) link() (string, float64) {
	switch r {
	case ruleManual:
		return linkManual, 1
	case ruleWorkID:
		return "work_id", 0.98
	case ruleEditionID:
		return "edition_id", 0.97
	case ruleFolder:
		return "folder", 0.93
	case ruleSeries:
		return "series", 0.92
	case ruleTitleAuthor:
		return "title_author", 0.9
	default:
		return "single", 1
	}
}

// claim is a work ID an edition's file or metadata provider names. value is
// what two claims are compared by: the content ID it derives, or the raw
// value when it derives none.
type claim struct {
	provider  string
	value     string
	contentID string
	file      bool
	changedAt time.Time
}

type edition struct {
	id    string
	kind  string
	title string // normalized by the database, which writes "one" as "1"
	parts titleParts
	// author is the personKey of the first author, series the lower-case name.
	author      string
	series      string
	seriesIndex *float64
	createdAt   time.Time
	// identifiedAt is when an admin last chose its identity, or the zero time.
	identifiedAt time.Time
	claims       []claim
	// editionIDs holds the IDs that name this edition, without the ASIN. Its files
	// may give an ISBN that others give too.
	editionIDs map[string]string
	asin       string
	rootPath   string
	folder     string
	inLibrary  bool
	missing    bool // none of its files is there any more
	workID     string
	linkSource string
	linkedAt   time.Time // when it came to workID
}

type work struct {
	id         string
	createdAt  time.Time
	anchoredAt time.Time
	members    []string
}

type pair [2]string

func pairOf(a, b string) pair { return pair{min(a, b), max(a, b)} }

// state is a set of editions with everything that relates them to each other:
// nothing outside it can be the same book as anything in it.
type state struct {
	editions map[string]*edition
	works    map[string]*work
	// confirmed and ignored hold what an admin decided about two editions.
	confirmed, ignored map[pair]bool
	// folders holds the pairs that are the only books in a folder, with that
	// folder.
	folders map[pair]string
	// taken holds the IDs of other items that a work could want.
	taken map[string]bool
	// renames lists the groups whose work takes another ID, in the order in
	// which the IDs become free.
	renames []*group
}

// group is one book as decide sees it: the editions that belong together and
// what to do with their works.
type group struct {
	editions []*edition
	links    []rule
	// work holds the editions from now on. When nil, a new one is created with
	// newID, or a generated ID when that is empty.
	work  *work
	newID string
	// dissolve lists the works merged into work, and rename the ID work takes
	// afterwards.
	dissolve []*work
	rename   string
	// weighed records that work's ID took account of what files and Identifies
	// said. It counts once: a later refresh may bring other editions, or answer
	// with another ID.
	weighed bool
}

// decide sorts the editions into books and gives each a work.
//
// The grouping is a function of the editions, the admin's decisions, the works'
// catalog IDs and which editions are in one book now, never of the edition being
// processed. So every edition of the set leads to the same answer, and once it is
// applied, deciding again changes nothing, or rarely one more time. Only where the
// rules contradict each other does it matter which editions came first.
//
// An edition in no library has files that were removed a short while ago, or
// that its library hides. Once it has a work it counts as if they were here.
func (st *state) decide() []*group {
	var editions []*edition
	for _, e := range st.editions {
		if e.takesPart() {
			editions = append(editions, e)
		}
	}
	slices.SortFunc(editions, func(a, b *edition) int {
		return cmp.Or(a.createdAt.Compare(b.createdAt), cmp.Compare(a.id, b.id))
	})
	groups := st.group(editions)
	st.assignWorks(groups)
	// The works that stay choose their IDs first, and one may take the ID that
	// another gives up.
	for again := true; again; {
		again = false
		for _, g := range groups {
			if g.work != nil && g.rename == "" && st.settleID(g) {
				again = true
			}
		}
	}
	for _, g := range groups {
		if g.work == nil {
			g.newID = st.free(append(catalogIDs(g.editions), localIDs(g.editions[0])...))
			st.taken[g.newID] = g.newID != ""
		}
	}
	return groups
}

func (e *edition) takesPart() bool { return e.inLibrary || e.workID != "" }

// catalogs are those whose work IDs identify a book, the preferred one first.
var catalogs = [...]string{contentid.ProviderOpenLibrary, contentid.ProviderHardcover}

// workNames holds a work ID, or "", for each of catalogs.
type workNames [len(catalogs)]string

func (e *edition) claimIn(provider string) claim {
	for _, c := range e.claims {
		if c.provider == provider {
			return c
		}
	}
	return claim{}
}

func (e *edition) names(workID string) bool {
	return slices.ContainsFunc(e.claims, func(c claim) bool { return c.contentID == workID })
}

// statedSince reports whether a file, or else an Identify, has given the
// edition its ID in the catalog, or none there, since w took its own.
func (e *edition) statedSince(w *work, provider string) bool {
	if c := e.claimIn(provider); c.file {
		return c.changedAt.After(w.anchoredAt)
	}
	return e.identifiedAt.After(w.anchoredAt)
}

// movesTo returns the IDs that editions of w have been given that way, and
// nothing when w's own is one of them. Nothing else changes a catalog ID.
func (w *work) movesTo(editions []*edition, provider string) (ids []string) {
	for _, e := range editions {
		if id := e.claimIn(provider).contentID; id != "" && e.workID == w.id && e.statedSince(w, provider) {
			ids = append(ids, id)
		}
	}
	if slices.Contains(ids, w.id) {
		return nil
	}
	return ids
}

// workIDs returns the work IDs that each edition counts as naming, and the
// works with a catalog ID that it holds: no refresh merges two of one catalog.
// known adds to these what the editions of such a work name in the other
// catalog.
//
// A refresh may answer with another ID, but that alone moves no work. So when
// no edition names a work's ID any more, its editions count as naming it still,
// unless a file or an Identify moves them. One linked by hand always does.
func (st *state) workIDs(editions []*edition) (names, holds, known []workNames) {
	names, holds = make([]workNames, len(editions)), make([]workNames, len(editions))
	named, members := make(map[string]bool), make(map[string][]int)
	for i, e := range editions {
		for c, provider := range catalogs {
			names[i][c] = e.claimIn(provider).value
			named[names[i][c]] = true
		}
		members[e.workID] = append(members[e.workID], i)
	}
	for id, w := range st.works {
		provider, _, ok := contentid.ProviderAnchor(id)
		if !ok {
			continue
		}
		var mine []*edition
		for _, i := range members[id] {
			mine = append(mine, editions[i])
		}
		if len(w.movesTo(mine, provider)) > 0 {
			continue
		}
		c := slices.Index(catalogs[:], provider)
		namedInside := slices.ContainsFunc(members[id], func(i int) bool { return names[i][c] == id })
		for _, i := range members[id] {
			if editions[i].linkSource == linkManual || !named[id] {
				names[i][c] = id
			}
			if names[i][c] == id || !namedInside {
				holds[i][c] = id
			}
		}
	}
	known = slices.Clone(holds)
	for i, e := range editions {
		own, _, ok := contentid.ProviderAnchor(e.workID)
		for c, provider := range catalogs {
			if ok && provider != own {
				known[i][c] = names[i][c]
			}
		}
	}
	return names, holds, known
}

type edge struct {
	rule   rule
	joined bool // the two are in one book now
	a, b   int
}

// group sorts the editions, oldest first, into books. It takes the pairs that
// a rule holds for, the strongest rule first, and joins their books unless
// something keeps those apart. Of one rule it takes the pairs that are in one
// book now first, so that no newcomer parts them, and then the oldest editions.
func (st *state) group(editions []*edition) []*group {
	names, holds, known := st.workIDs(editions)
	bookOf, members := make([]int, len(editions)), make([][]int, len(editions))
	pinned := make([]string, len(editions)) // by book, the work of an edition linked by hand
	links := make([]rule, len(editions))
	for i, e := range editions {
		bookOf[i], members[i], links[i] = i, []int{i}, ruleSingle
		if e.linkSource == linkManual {
			pinned[i], links[i] = e.workID, ruleManual
		}
	}
	join := func(a, b int) {
		a, b = min(a, b), max(a, b)
		for _, i := range members[b] {
			bookOf[i] = a
		}
		members[a], members[b] = append(members[a], members[b]...), nil
		pinned[a] = cmp.Or(pinned[a], pinned[b])
	}
	byHand := make(map[string]int) // by work, the book of its editions linked by hand
	for i, e := range editions {
		if e.linkSource != linkManual {
			continue
		}
		if book, ok := byHand[e.workID]; ok {
			join(book, i)
		} else {
			byHand[e.workID] = i
		}
	}
	// keptApart reports whether two books may not become one by r.
	keptApart := func(a, b []int, r rule) bool {
		if r >= ruleFolder && conflictingBooks(a, b, names, names) {
			return true
		}
		// No refresh merges two works of one catalog, nor one after the other into a
		// third, whose ID is from the other catalog but whose editions name the first.
		if r != ruleManual && (conflictingBooks(a, b, holds, known) || conflictingBooks(b, a, holds, known)) {
			return true
		}
		return slices.ContainsFunc(a, func(i int) bool {
			return slices.ContainsFunc(b, func(j int) bool {
				return st.apart(editions[i], editions[j], r)
			})
		})
	}
	edges := st.edges(editions, names)
	for _, e := range edges {
		a, b := bookOf[e.a], bookOf[e.b]
		// An edition linked by hand is never moved, so two works that hold one
		// each stay apart.
		if a != b && (pinned[a] == "" || pinned[b] == "") && !keptApart(members[a], members[b], e.rule) {
			join(a, b)
		}
	}
	for _, e := range edges {
		if bookOf[e.a] == bookOf[e.b] {
			links[e.a], links[e.b] = min(links[e.a], e.rule), min(links[e.b], e.rule)
		}
	}
	var groups []*group
	for _, book := range members {
		if len(book) == 0 {
			continue
		}
		slices.Sort(book)
		g := &group{}
		for _, i := range book {
			g.editions, g.links = append(g.editions, editions[i]), append(g.links, links[i])
		}
		groups = append(groups, g)
	}
	return groups
}

// edges returns the pairs of editions that a link rule holds for, in the order
// in which group takes them. Editions are compared only with those that share
// what a rule looks at.
func (st *state) edges(editions []*edition, names []workNames) []edge {
	var edges []edge
	add := func(r rule, a, b int) {
		joined := editions[a].workID != "" && editions[a].workID == editions[b].workID
		edges = append(edges, edge{r, joined, min(a, b), max(a, b)})
	}
	index := make(map[string]int, len(editions))
	type key struct {
		rule  rule
		value string
	}
	sharing := make(map[key][]int)
	share := func(i int, r rule, values ...string) {
		if !slices.Contains(values, "") {
			k := key{r, strings.Join(values, "\x00")}
			sharing[k] = append(sharing[k], i)
		}
	}
	for i, e := range editions {
		index[e.id] = i
		for c, id := range names[i] {
			share(i, ruleWorkID, catalogs[c], id)
		}
		for provider, id := range e.editionIDs {
			share(i, ruleEditionID, provider, id)
		}
		if e.seriesIndex != nil {
			share(i, ruleSeries, e.author, e.series, strconv.FormatFloat(*e.seriesIndex, 'g', -1, 64))
		}
		share(i, ruleTitleAuthor, e.author, e.title)
	}
	for k, near := range sharing {
		for n, b := range near {
			for _, a := range near[:n] {
				if !tellsApart(k.rule, editions[a], editions[b]) {
					add(k.rule, a, b)
				}
			}
		}
	}
	between := func(p pair, r rule, holds func(a, b *edition) bool) {
		a, okA := index[p[0]]
		b, okB := index[p[1]]
		if okA && okB && holds(editions[a], editions[b]) {
			add(r, a, b)
		}
	}
	for p := range st.confirmed {
		between(p, ruleManual, func(_, _ *edition) bool { return true })
	}
	for p := range st.folders {
		between(p, ruleFolder, st.sharesTitleFolder)
	}
	slices.SortFunc(edges, func(x, y edge) int {
		return cmp.Or(cmp.Compare(x.rule, y.rule), trueFirst(x.joined, y.joined), cmp.Compare(x.a, y.a), cmp.Compare(x.b, y.b))
	})
	return edges
}

// sharesTitleFolder holds for an audiobook and an ebook that are the only
// books in a folder, one directly in it and the other there too or one folder
// down. A folder named after the author says nothing about a title.
func (st *state) sharesTitleFolder(a, b *edition) bool {
	folder := st.folders[pairOf(a.id, b.id)]
	if folder == "" || a.kind == b.kind || a.folder != folder && b.folder != folder {
		return false
	}
	for _, e := range []*edition{a, b} {
		if e.folder != folder && filepath.Dir(e.folder) != folder || personKey(filepath.Base(folder)) == e.author {
			return false
		}
	}
	return true
}

// apart reports whether two editions may not share a book that r would make.
func (st *state) apart(a, b *edition, r rule) bool {
	return st.ignored[pairOf(a.id, b.id)] || tellsApart(r, a, b)
}

// tellsApart reports whether the metadata of two editions outweighs r.
func tellsApart(r rule, a, b *edition) bool {
	switch r {
	case ruleEditionID:
		// Files often repeat the ISBN of a box set, or of its first book, on every
		// volume.
		return differentBooks(a, b) || a.author != "" && b.author != "" && a.author != b.author || unrelatedTitles(a, b)
	case ruleSeries, ruleTitleAuthor:
		return differentBooks(a, b)
	}
	return false
}

// differentBooks reports whether the metadata of two editions says that they
// are not the same book: another position, a box set and one of its books, or
// two titles that differ only in their numbers. "Part 1" and "Part 2" of one
// recording carry the same series position but are not two editions of the book.
func differentBooks(a, b *edition) bool {
	if differentPositions(a.seriesIndex, b.seriesIndex) {
		return true
	}
	if a.title == b.title {
		return false
	}
	x, y := a.titleParts(), b.titleParts()
	return x.boxSet != y.boxSet || x.words == y.words && x.numbers != y.numbers
}

// unrelatedTitles reports whether each of two titles has a word that the other
// lacks, which an empty one does not. The titles of one book differ by a
// subtitle, the name of its series or a word such as "unabridged"; a translation
// has an ISBN of its own.
func unrelatedTitles(a, b *edition) bool {
	lacksOne := func(title, other []string) bool {
		return slices.ContainsFunc(title, func(word string) bool { return !slices.Contains(other, word) })
	}
	x, y := a.titleParts().telling, b.titleParts().telling
	return lacksOne(x, y) && lacksOne(y, x)
}

// emptyWords say nothing about which book a title names.
var emptyWords = []string{"the", "a", "an", "unabridged", "abridged", "audiobook", "ebook"}

// titleParts is what two titles are compared by. An edition keeps it, since
// thousands can share an ID and each pair of them is compared.
type titleParts struct {
	of             string
	boxSet         bool
	words, numbers string
	// telling holds all words but emptyWords, unless the title has no others.
	telling []string
}

func (e *edition) titleParts() *titleParts {
	if e.parts.of != e.title {
		words, numbers := splitNumbers(e.title)
		all := strings.Fields(e.title)
		telling := slices.DeleteFunc(slices.Clone(all), func(word string) bool { return slices.Contains(emptyWords, word) })
		if len(telling) == 0 {
			telling = all
		}
		e.parts = titleParts{of: e.title, boxSet: isBoxSet(e.title), words: strings.Join(words, " "), numbers: strings.Join(numbers, " "), telling: telling}
	}
	return &e.parts
}

func differentPositions(a, b *float64) bool { return a != nil && b != nil && *a != *b }

// conflictingBooks reports whether two books have works in one catalog, those of
// a in ours and those of b in theirs, and none there in common.
func conflictingBooks(a, b []int, ours, theirs []workNames) bool {
	for c := range catalogs {
		have := make(map[string]bool)
		for _, i := range a {
			have[ours[i][c]] = true
		}
		delete(have, "")
		other, shared := false, false
		for _, i := range b {
			other, shared = other || theirs[i][c] != "", shared || have[theirs[i][c]]
		}
		if len(have) > 0 && other && !shared {
			return true
		}
	}
	return false
}

// trueFirst compares two values so that true comes before false.
func trueFirst(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return -1
	}
	return 1
}

// seeker is a work with the groups its editions are in, in the order in which it
// would stay with them: one that has a file before one whose files are missing,
// which may be deleted soon, then one that names the work's catalog ID, then the
// earliest linked. One linked by hand has that edition's group only.
type seeker struct {
	*work
	manual bool
	groups []*group
}

// rank orders the works that one group may keep: one linked by hand, then by
// catalog, then the oldest. Of two in one catalog, the one with editions in
// other groups comes last, or a refresh that moves an edition would take the
// other's ID away.
func (s *seeker) rank() []int {
	provider, _, ok := contentid.ProviderAnchor(s.id)
	switch {
	case s.manual:
		return []int{0}
	case ok:
		return []int{1 + slices.Index(catalogs[:], provider), len(s.groups)}
	}
	return []int{1 + len(catalogs)}
}

// assignWorks says which group each work goes with. What people keep on a work
// is about its editions, so it goes only where one of them is: with the one
// linked by hand, else with the first in the order of seeker whose group has no
// better work. A work without a group is merged into the one its editions join.
func (st *state) assignWorks(groups []*group) {
	works := make(map[string]*seeker)
	for id, w := range st.works {
		works[id] = &seeker{work: w}
	}
	groupOf := make(map[*edition]*group)
	var members []*edition
	for _, g := range groups {
		for _, e := range g.editions {
			if s := works[e.workID]; s != nil {
				members, groupOf[e] = append(members, e), g
				s.manual = s.manual || e.linkSource == linkManual
			}
		}
	}
	slices.SortFunc(members, func(a, b *edition) int {
		return cmp.Or(trueFirst(!a.missing, !b.missing), trueFirst(a.names(a.workID), b.names(b.workID)), a.linkedAt.Compare(b.linkedAt), a.createdAt.Compare(b.createdAt), cmp.Compare(a.id, b.id))
	})
	for _, e := range members {
		s := works[e.workID]
		if (!s.manual || e.linkSource == linkManual) && !slices.Contains(s.groups, groupOf[e]) {
			s.groups = append(s.groups, groupOf[e])
		}
	}

	kept := make(map[*group]*seeker)
	// place finds s a group. When each has a work, and s cannot be merged
	// because its editions are in several, another gives way: one that can be
	// merged, but not with one of its own catalog, or one that has another place
	// to go, or else any that can be merged.
	var place func(s *seeker, tried map[*seeker]bool) bool
	place = func(s *seeker, tried map[*seeker]bool) bool {
		give := func(way func(other *seeker) bool) bool {
			for _, g := range s.groups {
				if other := kept[g]; other == nil || len(s.groups) > 1 && !other.manual && way(other) {
					kept[g] = s
					return true
				}
			}
			return false
		}
		none := func(*seeker) bool { return false }
		whole := func(o *seeker) bool { return len(o.groups) == 1 }
		otherCatalog := func(o *seeker) bool {
			return whole(o) && (!contentid.IsProviderAnchored(s.id) || s.rank()[0] != o.rank()[0])
		}
		moves := func(o *seeker) bool {
			if tried[o] {
				return false
			}
			tried[o] = true
			return place(o, tried)
		}
		return give(none) || give(otherCatalog) || give(moves) || give(whole)
	}
	ranked := slices.SortedFunc(maps.Values(works), func(a, b *seeker) int {
		return cmp.Or(slices.Compare(a.rank(), b.rank()), a.createdAt.Compare(b.createdAt), cmp.Compare(a.id, b.id))
	})
	for _, s := range ranked {
		place(s, map[*seeker]bool{s: true})
	}
	for g, s := range kept {
		g.work = s.work
	}
	for _, s := range ranked {
		if len(s.groups) == 0 || slices.ContainsFunc(s.groups, func(g *group) bool { return kept[g] == s }) {
			continue
		}
		g := s.groups[0]
		g.dissolve = append(g.dissolve, s.work)
		st.taken[s.id] = false
		// A local work takes over the catalog ID before another can.
		if g.rename == "" && contentid.IsProviderAnchored(s.id) && !contentid.IsProviderAnchored(g.work.id) {
			st.rename(g, s.id)
		}
	}
}

func (st *state) rename(g *group, id string) {
	g.rename = id
	st.renames = append(st.renames, g)
	st.taken[id], st.taken[g.work.id] = true, false
}

// settleID decides the content ID of the group's work, and reports whether it
// is another one. A local work takes a catalog ID its editions name. One with a
// catalog ID takes another only when an edition it already had moves it there.
// An ID that another item has is left to it.
func (st *state) settleID(g *group) bool {
	var ids []string
	if provider, _, ok := contentid.ProviderAnchor(g.work.id); ok {
		ids = g.work.movesTo(g.editions, provider)
		g.weighed = slices.ContainsFunc(g.editions, func(e *edition) bool { return e.statedSince(g.work, provider) })
	} else {
		ids = catalogIDs(g.editions)
	}
	id := st.free(ids)
	if id != "" {
		st.rename(g, id)
	}
	return id != ""
}

// free returns the first of ids that no item has, or "".
func (st *state) free(ids []string) string {
	for _, id := range ids {
		if !st.taken[id] {
			return id
		}
	}
	return ""
}

// catalogIDs returns the content IDs the editions' claims derive: a file's
// claim before a provider's, then OpenLibrary before Hardcover, then the oldest
// edition's.
func catalogIDs(editions []*edition) (ids []string) {
	for _, file := range []bool{true, false} {
		for _, provider := range catalogs {
			for _, e := range editions {
				if c := e.claimIn(provider); c.file == file && c.contentID != "" {
					ids = append(ids, c.contentID)
				}
			}
		}
	}
	return ids
}
