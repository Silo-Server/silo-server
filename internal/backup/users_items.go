package backup

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/historyimport"
)

// Interactive profile imports can match only titles in a current library.
// Administrative restores and export inventory include retained rows.
type itemScope uint8

const (
	listedItems itemScope = iota
	includeRetainedItems
)

// itemResolver maps a document's content ids to this server's catalog. A
// content id this catalog holds is the same item (content ids are
// deterministic). One that a book of this server gave up is that book, under
// the id it has now, also when another book has taken the old one. An audiobook
// or ebook that merged into another is that one when it is the only one of its kind
// in the book, and else the book, which no progress or play is written on. Any other is
// matched by the provider ids the document recorded, through the history import
// matcher. Items it cannot map are recorded by title for the report.
type itemResolver struct {
	scope     itemScope
	refs      map[string]ItemRef
	present   map[string]bool
	matched   map[string]string
	unmatched map[string]string
	hidden    map[string]string
}

// newItemResolver checks every ID in one read, then batches provider
// lookups for remaining refs. Both use q so a transaction never waits on
// a second connection from the same pool.
//
// writtenAt is when this server wrote the document, or zero when another did.
func newItemResolver(ctx context.Context, q queryer, refs []ItemRef, extra []string, scope itemScope, writtenAt time.Time) (*itemResolver, error) {
	r := &itemResolver{scope: scope, refs: map[string]ItemRef{}, present: map[string]bool{}, matched: map[string]string{},
		unmatched: map[string]string{}, hidden: map[string]string{}}
	ids := map[string]bool{}
	for _, ref := range refs {
		r.refs[ref.ContentID] = ref
		ids[ref.ContentID] = true
	}
	for _, id := range extra {
		ids[id] = true
	}
	if len(ids) == 0 {
		return r, nil
	}
	if !writtenAt.IsZero() {
		moved, err := catalog.BookIDsMovedSince(ctx, q, slices.Collect(maps.Keys(ids)), writtenAt)
		if err != nil {
			return nil, err
		}
		if err := r.matchMoved(ctx, q, moved); err != nil {
			return nil, err
		}
		maps.DeleteFunc(ids, func(id string, _ bool) bool { return moved[id] != "" })
	}
	var err error
	if r.present, err = r.held(ctx, q, slices.Collect(maps.Keys(ids))); err != nil {
		return nil, err
	}
	maps.DeleteFunc(ids, func(id string, _ bool) bool { return r.present[id] })
	if err := r.followBooks(ctx, q, slices.Collect(maps.Keys(ids))); err != nil {
		return nil, err
	}
	if err := r.matchAll(ctx, q); err != nil {
		return nil, err
	}
	return r, nil
}

// followBooks maps each of ids that a book or an edition of one had before to
// the item it is now.
func (r *itemResolver) followBooks(ctx context.Context, q queryer, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	moved, err := catalog.MovedBookIDs(ctx, q, ids)
	if err != nil {
		return err
	}
	return r.matchMoved(ctx, q, moved)
}

// matchMoved matches each id in moved to its new one, unless that book is gone since.
func (r *itemResolver) matchMoved(ctx context.Context, q queryer, moved map[string]string) error {
	if len(moved) == 0 {
		return nil
	}
	var ids, books, kinds []string
	for id, now := range moved {
		ids, books, kinds = append(ids, id), append(books, now), append(kinds, r.refs[id].Kind)
	}
	editions, err := catalog.OnlyEditions(ctx, q, ids, books, kinds)
	if err != nil {
		return err
	}
	maps.Copy(moved, editions)
	here, err := r.held(ctx, q, slices.Collect(maps.Values(moved)))
	if err != nil {
		return err
	}
	for id, now := range moved {
		if here[now] {
			r.matched[id] = now
		}
	}
	return nil
}

// held returns those of ids that the catalog has for the resolver's scope.
func (r *itemResolver) held(ctx context.Context, q queryer, ids []string) (map[string]bool, error) {
	if r.scope == listedItems {
		// Treat a removed ID as absent before deciding which refs need a
		// provider lookup. The target profile's limits apply to both below.
		return catalog.FilterListedContentIDs(ctx, q, ids, access.Scope{})
	}
	// One index lookup per id in each table: written as EXISTS per id with
	// OR, Postgres hashes every key of a large table for each account.
	found, err := collectStringsArgs(ctx, q, `
		SELECT content_id FROM media_items WHERE content_id = ANY($1::text[])
		UNION ALL SELECT content_id FROM episodes WHERE content_id = ANY($1::text[])
		UNION ALL SELECT content_id FROM seasons WHERE content_id = ANY($1::text[])`, ids)
	if err != nil {
		return nil, fmt.Errorf("finding items: %w", err)
	}
	held := make(map[string]bool, len(found))
	for _, id := range found {
		held[id] = true
	}
	return held, nil
}

// matchAll matches every other ref the catalog does not hold by its provider
// ids; one without any matches nothing.
func (r *itemResolver) matchAll(ctx context.Context, q queryer) error {
	var sources []string
	var records []historyimport.Record
	for _, source := range slices.Sorted(maps.Keys(r.refs)) {
		if r.present[source] || r.matched[source] != "" {
			continue
		}
		record, matchable := matchRecord(r.refs[source])
		if !matchable {
			r.matched[source] = ""
			continue
		}
		sources, records = append(sources, source), append(records, record)
	}
	if len(records) == 0 {
		return nil
	}
	match := historyimport.MatchAllOn
	if r.scope == includeRetainedItems {
		match = historyimport.MatchAllForRestore
	}
	matches, err := match(ctx, q, records)
	if err != nil {
		return fmt.Errorf("matching items: %w", err)
	}
	for i, source := range sources {
		r.matched[source] = ""
		if matches[i] != nil {
			r.matched[source] = matches[i].MediaItemID
		}
	}
	return nil
}

func (r *itemResolver) Resolve(ctx context.Context, source string) (string, bool, error) {
	local, ok, err := r.find(ctx, source)
	if err == nil && !ok {
		r.unmatched[source] = r.label(source)
	}
	return local, ok, err
}

// contentFilter applies the profile's libraries (nil when unrestricted)
// and maturity limits to the catalog chosen for this operation.
type contentFilter struct {
	libraries []int
	limits    access.MaturityLimits
}

// visibleTo resolves through r and leaves out items the profile may not see,
// so an import never gives a profile data about titles hidden from it.
func (r *itemResolver) visibleTo(ctx context.Context, tx pgx.Tx, f contentFilter) (*filteredItems, error) {
	v := &filteredItems{r: r, tx: tx, filter: f, visible: map[string]bool{}}
	// Every item the resolver can return, checked at once.
	ids := slices.Collect(maps.Keys(r.present))
	for _, local := range r.matched {
		if local != "" {
			ids = append(ids, local)
		}
	}
	if err := v.check(ctx, ids); err != nil {
		return nil, err
	}
	return v, nil
}

// filteredItems is an itemResolver seen through one profile's access.
type filteredItems struct {
	r       *itemResolver
	tx      pgx.Tx
	filter  contentFilter
	visible map[string]bool
}

func (v *filteredItems) check(ctx context.Context, ids []string) error {
	var todo []string
	for _, id := range ids {
		if _, done := v.visible[id]; !done {
			todo = append(todo, id)
		}
	}
	if len(todo) == 0 {
		return nil
	}
	var ok map[string]bool
	var err error
	if v.r.scope == listedItems {
		ok, err = catalog.FilterListedContentIDs(ctx, v.tx, todo, access.Scope{
			AllowedLibraryIDs: v.filter.libraries, MaturityLimits: v.filter.limits,
		})
	} else {
		ok, err = catalog.FilterAccessibleContentIDsInTransaction(ctx, v.tx, todo, v.filter.libraries, nil, v.filter.limits)
	}
	if err != nil {
		return fmt.Errorf("checking access to items: %w", err)
	}
	for _, id := range todo {
		v.visible[id] = ok[id]
	}
	return nil
}

func (v *filteredItems) Resolve(ctx context.Context, source string) (string, bool, error) {
	local, ok, err := v.r.Resolve(ctx, source)
	if err != nil || !ok {
		return "", false, err
	}
	if err := v.check(ctx, []string{local}); err != nil {
		return "", false, err
	}
	if !v.visible[local] {
		v.r.hidden[source] = v.r.label(source)
		return "", false, nil
	}
	return local, true, nil
}

func (r *itemResolver) find(_ context.Context, source string) (string, bool, error) {
	if r.present[source] {
		return source, true, nil
	}
	local := r.matched[source]
	return local, local != "", nil
}

// matchRecord turns a ref into a matcher record; false when it carries
// nothing a match can use.
func matchRecord(ref ItemRef) (historyimport.Record, bool) {
	rec := historyimport.Record{Title: ref.Title, Year: ref.Year, IMDbID: ref.IMDbID, TMDBID: ref.TMDBID, TVDBID: ref.TVDBID}
	switch ref.Kind {
	case historyimport.KindMovie, historyimport.KindSeries:
		rec.Kind = ref.Kind
		return rec, ref.IMDbID != "" || ref.TMDBID != "" || ref.TVDBID != ""
	case historyimport.KindEpisode:
		rec.Kind = historyimport.KindEpisode
		rec.SeasonNumber, rec.EpisodeNumber = ref.Season, ref.Episode
		if s := ref.Series; s != nil {
			rec.SeriesTitle, rec.SeriesYear, rec.SeriesIMDbID, rec.SeriesTMDBID, rec.SeriesTVDBID = s.Title, s.Year, s.IMDbID, s.TMDBID, s.TVDBID
		}
		return rec, rec.IMDbID != "" || rec.TMDBID != "" || rec.TVDBID != "" || rec.SeriesIMDbID != "" || rec.SeriesTMDBID != "" || rec.SeriesTVDBID != ""
	}
	return rec, false
}

func (r *itemResolver) label(source string) string {
	if ref, ok := r.refs[source]; ok {
		return ref.label()
	}
	return source
}

// maxListedTitles bounds the titles a report lists.
const maxListedTitles = 200

// localIDs returns every item of this server that the documents name.
func (r *itemResolver) localIDs() []string {
	ids := slices.Collect(maps.Values(r.matched))
	for id, here := range r.present {
		if here {
			ids = append(ids, id)
		}
	}
	return ids
}

// unmatchedTitles lists the items the resolver could not map, by title.
func (r *itemResolver) unmatchedTitles() []string { return sortedLabels(r.unmatched) }

// hiddenTitles lists items left out because the profile cannot see them.
func (r *itemResolver) hiddenTitles() []string { return sortedLabels(r.hidden) }

func sortedLabels(m map[string]string) []string {
	out := slices.Sorted(maps.Values(m))
	if len(out) > maxListedTitles {
		more := len(out) - maxListedTitles
		out = append(out[:maxListedTitles], fmt.Sprintf("and %d more", more))
	}
	return out
}
