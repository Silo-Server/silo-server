package bookworks

import (
	"cmp"
	"maps"
	"path/filepath"
	"slices"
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
}

type edition struct {
	id    string
	kind  string
	title string // normalized by the database, which writes "one" as "1"
	// author is the personKey of the first author, series the lower-case name.
	author           string
	series           string
	seriesIndex      *float64
	createdAt        time.Time
	identityChosenAt *time.Time
	claims           []claim
	// editionIDs holds the IDs that name this edition and no other of its type,
	// without the ASIN.
	editionIDs map[string]string
	asin       string
	rootPath   string
	folder     string
	inLibrary  bool
	workID     string
	linkSource string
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
}

// group is one book as decide sees it: the editions that belong together and
// what to do with their works.
type group struct {
	editions []*edition
	links    []rule
	// work holds the editions from now on. When nil, a new one is created with
	// the first ID of newIDs, or a generated ID.
	work   *work
	newIDs []string
	// dissolve lists the works merged into work, and rename the ID work takes
	// afterwards.
	dissolve []*work
	rename   string
	// confirmAnchor records that an admin's Identify confirmed work's ID.
	confirmAnchor bool
}

// decide sorts the editions into books and gives each a work.
//
// The grouping is a function of the editions, the admin's decisions and the
// works' catalog IDs, never of the edition being processed or of an automatic
// link. So every edition of the set leads to the same answer, and once it is
// applied, deciding again changes nothing.
//
// Editions in no library wait for their files to return. They stay with their
// work and take no part.
func (st *state) decide() []*group {
	var editions []*edition
	for _, e := range st.editions {
		if e.inLibrary {
			editions = append(editions, e)
		}
	}
	slices.SortFunc(editions, func(a, b *edition) int {
		return cmp.Or(a.createdAt.Compare(b.createdAt), cmp.Compare(a.id, b.id))
	})
	anchors := st.anchors(editions)
	groups := st.group(editions, anchors)
	st.assignWorks(groups, anchors)
	return groups
}

// anchor is what the editions say about a work's catalog ID.
type anchor struct {
	provider string
	// movesTo lists the IDs that files name, or else Identifies, instead of the
	// work's, which no edition names any more. The oldest edition's is first.
	movesTo []string
	// claims are the editions that name the work's ID.
	claims map[*edition]bool
}

// anchors reads the catalog ID of each work that has one against what the
// editions claim.
//
// A refresh may answer with another ID, but it never moves a work. So when no
// edition names a work's ID any more, its editions count as naming it still.
// Only a file, or an Identify made since the work took its ID, moves it. An
// edition linked by hand always counts as naming its work.
func (st *state) anchors(editions []*edition) map[*work]*anchor {
	anchors := make(map[*work]*anchor)
	for id, w := range st.works {
		provider, _, ok := contentid.ProviderAnchor(id)
		if !ok {
			continue
		}
		a := &anchor{provider: provider, claims: make(map[*edition]bool)}
		anchors[w] = a
		var members []*edition
		var files, identified []string
		named := false
		for _, e := range editions {
			c := e.claimIn(provider)
			mine := e.workID == id
			if mine {
				members = append(members, e)
			}
			switch {
			case c != nil && c.contentID == id:
				named = true
				a.claims[e] = true
			case !mine || c == nil || c.contentID == "":
			case c.file:
				files = append(files, c.contentID)
			case e.identityChosenAt != nil && e.identityChosenAt.After(w.anchoredAt):
				identified = append(identified, c.contentID)
			}
		}
		if a.movesTo = files; len(files) == 0 {
			a.movesTo = identified
		}
		if named {
			a.movesTo = nil
		}
		for _, e := range members {
			if e.linkSource == linkManual || !named && !a.moves() {
				a.claims[e] = true
			}
		}
	}
	return anchors
}

func (a *anchor) moves() bool { return len(a.movesTo) > 0 }

func (e *edition) claimIn(provider string) *claim {
	for i := range e.claims {
		if e.claims[i].provider == provider {
			return &e.claims[i]
		}
	}
	return nil
}

// workIDs returns the work ID the edition counts as naming in each catalog.
func workIDs(e *edition, anchors map[*work]*anchor) map[string]string {
	ids := make(map[string]string)
	for _, c := range e.claims {
		ids[c.provider] = c.value
	}
	for w, a := range anchors {
		if e.workID == w.id && a.claims[e] {
			ids[a.provider] = w.id
		}
	}
	return ids
}

type edge struct {
	rule rule
	a, b int
}

// group sorts the editions, oldest first, into books. It takes the pairs that
// a rule holds for, the strongest rule first and then the oldest editions, and
// joins their books unless something keeps those apart.
func (st *state) group(editions []*edition, anchors map[*work]*anchor) []*group {
	ids := make([]map[string]string, len(editions))
	works := make([]map[string]string, len(editions))
	bookOf := make([]int, len(editions))
	members := make([][]int, len(editions))
	for i, e := range editions {
		ids[i] = workIDs(e, anchors)
		works[i] = make(map[string]string)
		for w, a := range anchors {
			if ids[i][a.provider] == w.id && !a.moves() {
				works[i][a.provider] = w.id
			}
		}
		bookOf[i], members[i] = i, []int{i}
	}
	join := func(a, b int) {
		a, b = min(bookOf[a], bookOf[b]), max(bookOf[a], bookOf[b])
		if a == b {
			return
		}
		for _, i := range members[b] {
			bookOf[i] = a
		}
		members[a], members[b] = append(members[a], members[b]...), nil
	}
	pinned := func(book int) string {
		for _, i := range members[book] {
			if editions[i].linkSource == linkManual {
				return editions[i].workID
			}
		}
		return ""
	}
	var edges []edge
	for b, eb := range editions {
		for a, ea := range editions[:b] {
			if ea.linkSource == linkManual && eb.linkSource == linkManual && ea.workID == eb.workID {
				join(a, b)
			}
			if r := st.match(ea, eb, ids[a], ids[b]); r != 0 {
				edges = append(edges, edge{r, a, b})
			}
		}
	}
	slices.SortFunc(edges, func(x, y edge) int {
		return cmp.Or(cmp.Compare(x.rule, y.rule), cmp.Compare(x.a, y.a), cmp.Compare(x.b, y.b))
	})
	for _, e := range edges {
		a, b := bookOf[e.a], bookOf[e.b]
		if a == b {
			continue
		}
		// An edition linked by hand is never moved, so two works that hold one
		// each stay apart.
		if pa, pb := pinned(a), pinned(b); pa != "" && pb != "" {
			continue
		}
		if !slices.ContainsFunc(members[a], func(i int) bool {
			return slices.ContainsFunc(members[b], func(j int) bool {
				return st.apart(editions[i], editions[j], e.rule) ||
					// No refresh merges two works of one catalog.
					e.rule != ruleManual && conflicting(works[i], works[j])
			})
		}) && (e.rule < ruleFolder || !conflictingBooks(members[a], members[b], ids)) {
			join(a, b)
		}
	}

	links := make([]rule, len(editions))
	for i, e := range editions {
		links[i] = ruleSingle
		if e.linkSource == linkManual {
			links[i] = ruleManual
		}
	}
	for _, e := range edges {
		if bookOf[e.a] == bookOf[e.b] {
			links[e.a], links[e.b] = min(links[e.a], e.rule), min(links[e.b], e.rule)
		}
	}
	var groups []*group
	for book := range members {
		if len(members[book]) == 0 {
			continue
		}
		slices.Sort(members[book])
		g := &group{}
		for _, i := range members[book] {
			g.editions, g.links = append(g.editions, editions[i]), append(g.links, links[i])
		}
		groups = append(groups, g)
	}
	return groups
}

// match returns the first link rule that holds between two editions, or 0. It
// gives the same answer for (b, a).
func (st *state) match(a, b *edition, aIDs, bIDs map[string]string) rule {
	shares := func(a, b map[string]string) bool {
		for provider, id := range a {
			if b[provider] == id {
				return true
			}
		}
		return false
	}
	sameAuthor := a.author != "" && a.author == b.author
	switch {
	case st.confirmed[pairOf(a.id, b.id)]:
		return ruleManual
	case shares(aIDs, bIDs):
		return ruleWorkID
	case shares(a.editionIDs, b.editionIDs):
		return ruleEditionID
	case st.sharesTitleFolder(a, b):
		return ruleFolder
	case sameAuthor && a.series != "" && a.series == b.series &&
		a.seriesIndex != nil && b.seriesIndex != nil && *a.seriesIndex == *b.seriesIndex &&
		!differentBooks(a, b):
		return ruleSeries
	case sameAuthor && a.title != "" && a.title == b.title && !differentBooks(a, b):
		return ruleTitleAuthor
	}
	return 0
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
	return st.ignored[pairOf(a.id, b.id)] || (r == ruleSeries || r == ruleTitleAuthor) && differentBooks(a, b)
}

// differentBooks reports whether the metadata of two editions says that they
// are not the same book: another position, a box set and one of its books, or
// two parts of one recording.
func differentBooks(a, b *edition) bool {
	return a.seriesIndex != nil && b.seriesIndex != nil && *a.seriesIndex != *b.seriesIndex ||
		a.title != b.title && (isBoxSet(a.title) != isBoxSet(b.title) || differentParts(a.title, b.title))
}

// conflicting reports whether a and b name different works in one catalog.
func conflicting(a, b map[string]string) bool {
	for provider, id := range a {
		if other := b[provider]; other != "" && other != id {
			return true
		}
	}
	return false
}

// conflictingBooks reports whether two books name different works in one
// catalog and have none there in common.
func conflictingBooks(a, b []int, ids []map[string]string) bool {
	for _, provider := range []string{contentid.ProviderOpenLibrary, contentid.ProviderHardcover} {
		var ours, theirs []string
		for _, i := range a {
			ours = append(ours, ids[i][provider])
		}
		for _, j := range b {
			theirs = append(theirs, ids[j][provider])
		}
		isEmpty := func(id string) bool { return id == "" }
		ours, theirs = slices.DeleteFunc(ours, isEmpty), slices.DeleteFunc(theirs, isEmpty)
		if len(ours) > 0 && len(theirs) > 0 &&
			!slices.ContainsFunc(ours, func(id string) bool { return slices.Contains(theirs, id) }) {
			return true
		}
	}
	return false
}

// assignWorks gives each group the best work it may keep, merges the works
// nobody keeps, and settles the IDs.
func (st *state) assignWorks(groups []*group, anchors map[*work]*anchor) {
	kept := make(map[*work]*group)
	for _, g := range groups {
		var options []*work
		for _, w := range st.works {
			if st.mayKeep(g, w, anchors[w]) {
				options = append(options, w)
			}
		}
		rank := func(w *work) int {
			switch {
			case g.pinnedTo(w):
				return 0
			case anchors[w] != nil && !anchors[w].moves():
				return 1 + anchorRank(w.id)
			case st.holdsAll(g, w):
				return 3
			}
			return 4
		}
		slices.SortFunc(options, func(a, b *work) int {
			return cmp.Or(cmp.Compare(rank(a), rank(b)), a.createdAt.Compare(b.createdAt), cmp.Compare(a.id, b.id))
		})
		for _, w := range options {
			if kept[w] == nil {
				g.work, kept[w] = w, g
				break
			}
		}
	}
	for _, w := range st.sortedWorks() {
		if kept[w] != nil {
			continue
		}
		for _, g := range groups {
			if g.work != nil && st.mayKeep(g, w, anchors[w]) {
				g.dissolve = append(g.dissolve, w)
				break
			}
		}
	}
	// The works that stay choose first, so that a new one can have an ID they
	// give up.
	for _, g := range groups {
		if g.work != nil {
			st.settleID(g, anchors[g.work])
		}
	}
	for _, g := range groups {
		if g.work != nil {
			continue
		}
		for _, id := range append([]string{bestClaim(g.editions)}, localIDs(g.editions[0])...) {
			if id != "" && !st.taken[id] {
				g.newIDs = append(g.newIDs, id)
			}
		}
		if len(g.newIDs) > 0 {
			st.taken[g.newIDs[0]] = true
		}
	}
}

// mayKeep reports whether g has a claim to w. A work goes with an edition
// linked to it by hand, else with the editions that name its catalog ID, or
// the ID that takes its place, else with any of its editions.
func (st *state) mayKeep(g *group, w *work, a *anchor) bool {
	var manual, naming, moving, member bool
	for _, e := range st.editions {
		if !e.inLibrary {
			continue
		}
		mine := slices.Contains(g.editions, e)
		if e.workID == w.id && e.linkSource == linkManual {
			if mine {
				return true
			}
			manual = true
		}
		if a != nil && a.claims[e] {
			naming = true
		}
		if a != nil && a.moves() && e.workID == w.id && e.names(a.movesTo[0]) {
			moving = true
		}
		member = member || mine && e.workID == w.id
	}
	switch {
	case manual:
		return false
	case naming:
		return slices.ContainsFunc(g.editions, func(e *edition) bool { return a.claims[e] })
	case moving:
		return slices.ContainsFunc(g.editions, func(e *edition) bool { return e.workID == w.id && e.names(a.movesTo[0]) })
	}
	return member
}

func (e *edition) names(workID string) bool {
	return slices.ContainsFunc(e.claims, func(c claim) bool { return c.contentID == workID })
}

func (g *group) pinnedTo(w *work) bool {
	return slices.ContainsFunc(g.editions, func(e *edition) bool { return e.linkSource == linkManual && e.workID == w.id })
}

func (st *state) holdsAll(g *group, w *work) bool {
	return !slices.ContainsFunc(w.members, func(id string) bool {
		e := st.editions[id]
		return e != nil && e.inLibrary && !slices.Contains(g.editions, e)
	})
}

// settleID decides the content ID of the group's work. A local work takes the
// catalog ID its editions name; one with a catalog ID keeps it unless a file
// or an Identify moved it. An ID that another item has is left to it, except a
// work merged into this one.
func (st *state) settleID(g *group, a *anchor) {
	id := bestClaim(g.editions)
	if a != nil {
		id = st.movedAnchor(g, a)
		g.confirmAnchor = slices.ContainsFunc(g.editions, func(e *edition) bool {
			return e.identityChosenAt != nil && e.identityChosenAt.After(g.work.anchoredAt) && e.names(g.work.id)
		})
	}
	if id == "" || st.taken[id] && !slices.ContainsFunc(g.dissolve, func(w *work) bool { return w.id == id }) {
		return
	}
	g.rename = id
	st.taken[id], st.taken[g.work.id] = true, false
}

// movedAnchor returns the ID that takes the place of the one g's work is
// anchored on, or "".
func (st *state) movedAnchor(g *group, a *anchor) string {
	for _, id := range a.movesTo {
		if slices.ContainsFunc(g.editions, func(e *edition) bool { return e.names(id) }) {
			return id
		}
	}
	if a.moves() {
		return ""
	}
	// A provider still names the ID, but a file of the same book names another.
	other := ""
	for _, e := range g.editions {
		c := e.claimIn(a.provider)
		if c == nil || !c.file {
			continue
		}
		if c.contentID == g.work.id {
			return ""
		}
		other = cmp.Or(other, c.contentID)
	}
	return other
}

// bestClaim returns the content ID the editions' claims derive: a file's claim
// before a provider's, then OpenLibrary before Hardcover, then the oldest
// edition's.
func bestClaim(editions []*edition) string {
	for _, file := range []bool{true, false} {
		for _, provider := range []string{contentid.ProviderOpenLibrary, contentid.ProviderHardcover} {
			for _, e := range editions {
				if c := e.claimIn(provider); c != nil && c.file == file && c.contentID != "" {
					return c.contentID
				}
			}
		}
	}
	return ""
}

// anchorRank orders works by the catalog that identifies them.
func anchorRank(workID string) int {
	if provider, _, _ := contentid.ProviderAnchor(workID); provider == contentid.ProviderOpenLibrary {
		return 0
	}
	return 1
}

func (st *state) sortedWorks() []*work {
	return slices.SortedFunc(maps.Values(st.works), func(a, b *work) int {
		return cmp.Or(a.createdAt.Compare(b.createdAt), cmp.Compare(a.id, b.id))
	})
}
