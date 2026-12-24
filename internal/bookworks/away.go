package bookworks

import (
	"cmp"
	"maps"
	"slices"

	"github.com/Silo-Server/silo-server/internal/contentid"
)

// joinAway brings each work whose files are all away to a group that is surely
// the same book, if there is one: a new file gets the book of the one it
// replaces, with its favorites. The folder, series and title rules do not count
// here. The groups stay as they are, so no edition comes or goes because of a
// file that is away. kept holds the works that the groups have.
func (st *state) joinAway(groups []*group, kept map[*group]*seeker) {
	var away []*work
	for _, id := range slices.Sorted(maps.Keys(st.works)) {
		if !slices.ContainsFunc(st.works[id].members, func(id string) bool { return st.editions[id] == nil || st.editions[id].active() }) {
			away = append(away, st.works[id])
		}
	}
	if len(away) == 0 {
		return
	}
	sharing := make(map[string][]*group)
	for _, g := range groups {
		for _, e := range g.editions {
			for _, key := range append(e.sharedKeys(nil), e.id) {
				sharing[key] = append(sharing[key], g)
			}
		}
	}
	confirmed := make(map[string][]string)
	for p := range st.confirmed {
		confirmed[p[0]], confirmed[p[1]] = append(confirmed[p[0]], p[1]), append(confirmed[p[1]], p[0])
	}
	// What makes a group surely the same book, the strongest first: an admin's
	// word, the ID of the book, or another ID.
	rules := []func(w *work, e *edition) []string{
		func(_ *work, e *edition) []string { return slices.Sorted(slices.Values(confirmed[e.id])) },
		func(w *work, _ *edition) []string { return []string{w.id} },
		func(w *work, e *edition) []string { return e.sharedKeys(w) },
	}
	// A group that took one may be free to take another.
	for left := -1; left != len(away); {
		left = len(away)
		for level, keys := range rules {
			away = slices.DeleteFunc(away, func(w *work) bool {
				g := st.groupFor(w, sharing, keys, level == 0)
				if g != nil {
					st.take(g, kept, w)
				}
				return g != nil
			})
		}
	}
}

// groupFor returns the first group that shares one of the keys of w's editions
// and may take w, or nil.
func (st *state) groupFor(w *work, sharing map[string][]*group, keys func(*work, *edition) []string, confirmed bool) *group {
	for _, id := range w.members {
		for _, key := range keys(w, st.editions[id]) {
			for _, g := range sharing[key] {
				if st.mayTake(g, w, confirmed) {
					return g
				}
			}
		}
	}
	return nil
}

// sharedKeys returns the work and edition IDs of the edition, without the work
// ID in the catalog that w has its ID from.
func (e *edition) sharedKeys(w *work) (keys []string) {
	for _, c := range e.claims {
		if w == nil || !sameCatalog(w.id, c.contentID) {
			keys = append(keys, c.value)
		}
	}
	for _, provider := range slices.Sorted(maps.Keys(e.editionIDs)) {
		keys = append(keys, provider+"\x00"+e.editionIDs[provider])
	}
	return keys
}

func sameCatalog(workID, other string) bool {
	a, _, okA := contentid.ProviderAnchor(workID)
	b, _, okB := contentid.ProviderAnchor(other)
	return okA && okB && a == b
}

// mayTake reports whether nothing keeps the group from w: an admin's word that
// two of the editions differ, or, unless an admin confirmed the match, another
// work of the same catalog. It counts the editions that follow the group's works
// while they are in no library.
func (st *state) mayTake(g *group, w *work, confirmed bool) bool {
	var ids []string
	for _, e := range g.editions {
		ids = append(ids, e.id)
	}
	works := slices.Clone(g.dissolve)
	if g.work != nil {
		if !confirmed && sameCatalog(cmp.Or(g.rename, g.work.id), w.id) {
			return false
		}
		works = append(works, g.work)
	}
	for _, mine := range works {
		for _, id := range mine.members {
			if e := st.editions[id]; e != nil && !e.active() {
				ids = append(ids, id)
			}
		}
	}
	return !slices.ContainsFunc(ids, func(a string) bool {
		return slices.ContainsFunc(w.members, func(b string) bool { return st.ignored[pairOf(a, b)] })
	})
}

// take gives w to the group. Of w and the work the group has, the better one
// stays, as in assignWorks. One that has editions in other groups too stays in
// any case, since w can be merged whole.
func (st *state) take(g *group, kept map[*group]*seeker, w *work) {
	mine, away := kept[g], &seeker{work: w, groups: []*group{g}}
	if mine != nil && (len(mine.groups) > 1 || mine.compare(away) < 0) {
		st.dissolve(g, w)
		return
	}
	g.work, kept[g] = w, away
	if mine != nil {
		st.dissolve(g, mine.work)
	}
}
