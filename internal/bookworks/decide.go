package bookworks

import (
	"cmp"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/contentid"
)

// rule is the reason an edition belongs to a work. Smaller is stronger, and
// the first that applies wins.
type rule int

const (
	noRule rule = iota
	ruleManual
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

// namesTheBook reports whether r rests on an ID or an admin rather than on
// matching metadata, which conflicting work IDs overrule.
func (r rule) namesTheBook() bool { return r <= ruleEditionID }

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
	id               string
	title            string
	titleNormalized  string
	author           string
	seriesName       string
	seriesIndex      *float64
	createdAt        time.Time
	identityChosenAt *time.Time
	claims           []claim
	providerIDs      map[string]string
	rootPath         string
	folder           string
	inLibrary        bool
	workID           string
	linkSource       string
}

type work struct {
	id         string
	createdAt  time.Time
	anchoredAt time.Time
	members    []string
}

// state is everything the decision about one edition reads: the edition, the
// ones it may belong with, and their works with every member.
type state struct {
	edition  *edition
	editions map[string]*edition
	works    map[string]*work
	// confirmed holds the editions an admin confirmed as the same book.
	confirmed map[string]bool
	// ignored holds the pairs an admin said are different books, both ways.
	ignored map[[2]string]bool
	// folderPair is the one edition of the other format in the same title
	// folder, and folder every edition there.
	folderPair string
	folder     map[string]bool
	// taken holds the local IDs of the edition that another item has.
	taken map[string]bool
}

// plan is what to do with the edition.
type plan struct {
	// work is the existing work the edition ends in. When empty, a new one is
	// created with the first free ID of newIDs, or a generated ID.
	work   string
	newIDs []string
	link   rule
	// dissolve lists the works merged into work, and rename the ID work takes
	// afterwards.
	dissolve []string
	rename   string
	// left is a work the edition leaves behind with other editions.
	left string
	// confirmAnchor records that an admin's Identify confirmed work's ID.
	confirmAnchor bool
}

type option struct {
	work *work
	rule rule
}

// decide applies the link rules to the edition.
//
// The result depends only on the current data, so a changed or removed ID, a
// corrected title or a deleted edition moves an automatic link the next time
// the edition is processed. A manual link never moves.
func (st *state) decide() plan {
	current := st.works[st.edition.workID]
	if current != nil && st.edition.linkSource == linkManual {
		return st.settle([]*work{current}, ruleManual)
	}
	alone := current != nil && len(current.members) == 1
	options := st.options(current, alone)
	if len(options) == 0 {
		if alone {
			return st.settle([]*work{current}, ruleSingle)
		}
		return st.separate(current)
	}
	group := []*work{options[0].work}
	if alone && current != options[0].work {
		// The edition leaves its work empty, so the work goes with it.
		group = append(group, current)
	}
	// Other works the edition also belongs with are the same book, so they
	// join now rather than when their own editions are next processed.
	for _, o := range options[1:] {
		if !slices.Contains(group, o.work) && st.mergeable(group, o.work, o.rule) {
			group = append(group, o.work)
		}
	}
	return st.settle(group, options[0].rule)
}

// options lists the works the edition may join, the best first.
func (st *state) options(current *work, alone bool) []option {
	best := make(map[string]rule)
	add := func(workID string, r rule) {
		if held, ok := best[workID]; !ok || r < held {
			best[workID] = r
		}
	}
	for _, other := range st.editions {
		if other == st.edition || st.works[other.workID] == nil {
			continue
		}
		// An edition in no library waits for its file to return. It keeps the
		// editions it is grouped with and offers itself to no other.
		if !other.inLibrary && other.workID != st.edition.workID {
			continue
		}
		if r := st.match(other); r != noRule {
			add(other.workID, r)
		}
	}
	for _, c := range st.edition.claims {
		if w := st.works[c.contentID]; w != nil && (w != current || !alone) {
			add(w.id, ruleWorkID)
		}
	}
	var options []option
	for id, r := range best {
		if w := st.works[id]; !st.blocked(w, r) {
			options = append(options, option{w, r})
		}
	}
	slices.SortFunc(options, func(a, b option) int {
		return cmp.Or(
			cmp.Compare(a.rule, b.rule),
			-compareBool(a.work == current, b.work == current),
			cmp.Compare(anchorRank(a.work.id), anchorRank(b.work.id)),
			a.work.createdAt.Compare(b.work.createdAt),
			cmp.Compare(a.work.id, b.work.id),
		)
	})
	return options
}

// match returns the first link rule that holds between the edition and other.
func (st *state) match(other *edition) rule {
	e := st.edition
	switch {
	case st.confirmed[other.id]:
		return ruleManual
	case sharesWorkID(e, other):
		return ruleWorkID
	case sharesEditionID(e, other):
		return ruleEditionID
	case st.sharesTitleFolder(other):
		return ruleFolder
	case sameSeriesPosition(e, other):
		return ruleSeries
	case sameTitleAndAuthor(e, other):
		return ruleTitleAuthor
	}
	return noRule
}

func sharesWorkID(a, b *edition) bool {
	return slices.ContainsFunc(a.claims, func(c claim) bool {
		return slices.ContainsFunc(b.claims, func(o claim) bool { return c.provider == o.provider && c.value == o.value })
	})
}

func sharesEditionID(a, b *edition) bool {
	for provider, value := range editionIDs(a) {
		if b.providerIDs[provider] == value {
			return true
		}
	}
	return false
}

// sharesTitleFolder holds for the one audiobook and one ebook of a folder. A
// pair linked that way stays while both are there, though a third edition
// arrived.
func (st *state) sharesTitleFolder(other *edition) bool {
	if st.folderPair != "" {
		return other.id == st.folderPair
	}
	source, _ := ruleFolder.link()
	return st.folder[other.id] && other.workID == st.edition.workID &&
		(other.linkSource == source || st.edition.linkSource == source)
}

func sameAuthor(a, b *edition) bool {
	key := personKey(a.author)
	return key != "" && key == personKey(b.author)
}

func sameSeriesPosition(a, b *edition) bool {
	key := titleKey(a.seriesName)
	return key != "" && key == titleKey(b.seriesName) &&
		a.seriesIndex != nil && b.seriesIndex != nil && *a.seriesIndex == *b.seriesIndex &&
		sameAuthor(a, b) &&
		isBoxSet(a.titleNormalized) == isBoxSet(b.titleNormalized) &&
		!differentParts(a.titleNormalized, b.titleNormalized)
}

func sameTitleAndAuthor(a, b *edition) bool {
	key := titleKey(a.title)
	return key != "" && key == titleKey(b.title) && sameAuthor(a, b)
}

// blocked reports whether something in w keeps the edition out of it although
// r holds with one of its editions.
func (st *state) blocked(w *work, r rule) bool {
	others := st.membersOf(w)
	others = slices.DeleteFunc(others, func(m *edition) bool { return m == st.edition })
	for _, m := range others {
		if st.ignored[[2]string{st.edition.id, m.id}] {
			return true
		}
	}
	if r.namesTheBook() {
		return false
	}
	var anchors []*work
	if w.id != st.edition.workID {
		// The edition may have named another work since w took its ID from it,
		// so w's own ID speaks only against an edition outside it.
		anchors = []*work{w}
	}
	if conflictingIDs(workIDs([]*edition{st.edition}, nil), workIDs(others, anchors)) {
		return true
	}
	if r == ruleFolder {
		return false
	}
	return slices.ContainsFunc(others, func(m *edition) bool {
		return conflictingPositions(st.edition, m) ||
			r == ruleSeries && differentParts(st.edition.titleNormalized, m.titleNormalized)
	})
}

// mergeable reports whether w is the same book as the works in group, given
// that r links the edition to w.
func (st *state) mergeable(group []*work, w *work, r rule) bool {
	ours, theirs := st.membersOf(group...), st.membersOf(w)
	// A manual link holds its edition to its work, so at most one work of a
	// merge can have one: the work that stays.
	if slices.ContainsFunc(ours, linkedManually) && slices.ContainsFunc(theirs, linkedManually) {
		return false
	}
	ours = append(ours, st.edition)
	if conflictingIDs(workIDs(ours, group), workIDs(theirs, []*work{w})) {
		return false
	}
	for _, a := range ours {
		for _, b := range theirs {
			if st.ignored[[2]string{a.id, b.id}] || !r.namesTheBook() && conflictingPositions(a, b) {
				return false
			}
		}
	}
	return true
}

func linkedManually(e *edition) bool { return e.linkSource == linkManual }

func conflictingPositions(a, b *edition) bool {
	return a.seriesIndex != nil && b.seriesIndex != nil && *a.seriesIndex != *b.seriesIndex
}

// workIDs collects the work IDs the editions claim and the works are anchored
// on, by provider.
func workIDs(editions []*edition, works []*work) map[string][]string {
	ids := make(map[string][]string)
	for _, e := range editions {
		for _, c := range e.claims {
			ids[c.provider] = append(ids[c.provider], c.value)
		}
	}
	for _, w := range works {
		if provider, _, ok := contentid.ProviderAnchor(w.id); ok {
			ids[provider] = append(ids[provider], w.id)
		}
	}
	return ids
}

// conflictingIDs reports whether a and b name different works in the same
// catalog.
func conflictingIDs(a, b map[string][]string) bool {
	for provider, ours := range a {
		theirs := b[provider]
		if len(theirs) > 0 && !slices.ContainsFunc(ours, func(id string) bool { return slices.Contains(theirs, id) }) {
			return true
		}
	}
	return false
}

// settle keeps one work of group, which holds the edition from now on, and
// gives it the ID its editions derive.
func (st *state) settle(group []*work, link rule) plan {
	keep := slices.MinFunc(group, func(a, b *work) int {
		return cmp.Or(
			-compareBool(slices.ContainsFunc(st.membersOf(a), linkedManually), slices.ContainsFunc(st.membersOf(b), linkedManually)),
			cmp.Compare(anchorRank(a.id), anchorRank(b.id)),
			cmp.Compare(slices.Index(group, a), slices.Index(group, b)),
		)
	})
	members := st.membersOf(group...)
	if !slices.Contains(members, st.edition) {
		members = append(members, st.edition)
	}
	id, confirmed := anchorFor(keep, members)
	if other := st.works[id]; other != nil && !slices.Contains(group, other) {
		if st.mergeable(group, other, ruleWorkID) {
			return st.settle(append(group, other), link)
		}
		id = keep.id
	}
	p := plan{work: keep.id, link: link, confirmAnchor: confirmed}
	if id != keep.id {
		p.rename = id
	}
	for _, w := range group {
		if w != keep {
			p.dissolve = append(p.dissolve, w.id)
		}
	}
	if current := st.works[st.edition.workID]; current != nil && !slices.Contains(group, current) {
		p.left = current.id
	}
	return p
}

// separate gives the edition a work of its own.
func (st *state) separate(current *work) plan {
	p := plan{link: ruleSingle}
	if current != nil {
		p.left = current.id
	}
	if id := bestClaim([]*edition{st.edition}, ""); id != "" && st.works[id] == nil {
		p.newIDs = append(p.newIDs, id)
	}
	for _, id := range localIDs(st.edition) {
		if !st.taken[id] {
			p.newIDs = append(p.newIDs, id)
		}
	}
	return p
}

// anchorFor returns the content ID w should have, given its editions.
//
// A local work takes the catalog ID its editions name. An anchored work keeps
// its ID, whatever a refresh now answers, unless a file names another work of
// that catalog or an admin's Identify chose one since w took its ID.
// confirmed reports that such an Identify named w's own ID.
func anchorFor(w *work, members []*edition) (id string, confirmed bool) {
	provider, _, anchored := contentid.ProviderAnchor(w.id)
	if !anchored {
		return cmp.Or(bestClaim(members, ""), w.id), false
	}
	var named, fileNamesOther, fileNamesIt bool
	var identified *edition
	for _, m := range members {
		chosen := m.identityChosenAt != nil && m.identityChosenAt.After(w.anchoredAt)
		for _, c := range m.claims {
			if c.provider != provider || c.contentID == "" {
				continue
			}
			if c.contentID == w.id {
				named = true
				fileNamesIt = fileNamesIt || c.file
				confirmed = confirmed || chosen
				continue
			}
			fileNamesOther = fileNamesOther || c.file
			if chosen {
				identified = m
			}
		}
	}
	switch {
	case fileNamesOther && !fileNamesIt:
		return bestClaim(members, provider), false
	case !named && identified != nil:
		return bestClaim([]*edition{identified}, provider), false
	}
	return w.id, confirmed
}

// bestClaim returns the content ID the editions' claims derive: a file's claim
// before a provider's, then OpenLibrary before Hardcover, then the oldest
// edition's. provider limits it to one catalog.
func bestClaim(editions []*edition, provider string) string {
	editions = slices.SortedFunc(slices.Values(editions), func(a, b *edition) int {
		return cmp.Or(a.createdAt.Compare(b.createdAt), cmp.Compare(a.id, b.id))
	})
	for _, file := range []bool{true, false} {
		for _, catalog := range []string{contentid.ProviderOpenLibrary, contentid.ProviderHardcover} {
			if provider != "" && provider != catalog {
				continue
			}
			for _, e := range editions {
				for _, c := range e.claims {
					if c.file == file && c.provider == catalog && c.contentID != "" {
						return c.contentID
					}
				}
			}
		}
	}
	return ""
}

// anchorRank orders works by how firmly they are identified.
func anchorRank(workID string) int {
	switch provider, _, _ := contentid.ProviderAnchor(workID); provider {
	case contentid.ProviderOpenLibrary:
		return 0
	case contentid.ProviderHardcover:
		return 1
	}
	return 2
}

func (st *state) membersOf(works ...*work) []*edition {
	var members []*edition
	for _, w := range works {
		for _, id := range w.members {
			if m := st.editions[id]; m != nil {
				members = append(members, m)
			}
		}
	}
	return members
}

func compareBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	}
	return -1
}
