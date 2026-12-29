package backup

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/historyimport"
)

// Interactive profile imports can match only titles in a current library.
// Administrative restores and export inventory include retained rows.
type itemScope uint8

const (
	listedItems itemScope = iota
	includeRetainedItems
)

// itemResolver maps a document's content ids to this server's catalog.
// Missing IDs and episodes whose provider IDs disagree go through the
// history import matcher. Items it cannot map are reported by title.
type itemResolver struct {
	scope     itemScope
	refs      map[string]ItemRef
	present   map[string]bool
	conflicts map[string]bool
	matched   map[string]string
	unmatched map[string]string
	hidden    map[string]string
}

// newItemResolver checks IDs and batches provider lookups for remaining
// refs. All reads use q so a transaction never waits on a second connection
// from the same pool. sameServer says the refs were written here.
func newItemResolver(ctx context.Context, q queryer, refs []ItemRef, extra []string, scope itemScope, sameServer bool) (*itemResolver, error) {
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
	if err := r.findPresent(ctx, q, slices.Collect(maps.Keys(ids))); err != nil {
		return nil, err
	}
	if err := r.checkEpisodeIDs(ctx, q, sameServer); err != nil {
		return nil, err
	}
	if err := r.matchAll(ctx, q); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *itemResolver) findPresent(ctx context.Context, q queryer, ids []string) error {
	if r.scope == listedItems {
		// Treat a removed ID as absent before deciding which refs need a
		// provider lookup. The target profile's limits apply to both below.
		found, err := catalog.FilterListedContentIDs(ctx, q, ids, access.Scope{})
		r.present = found
		return err
	}
	// One index lookup per id in each table: written as EXISTS per id with
	// OR, Postgres hashes every key of a large table for each account.
	found, err := collectStringsArgs(ctx, q, `
		SELECT content_id FROM media_items WHERE content_id = ANY($1::text[])
		UNION ALL SELECT content_id FROM episodes WHERE content_id = ANY($1::text[])
		UNION ALL SELECT content_id FROM seasons WHERE content_id = ANY($1::text[])`, ids)
	if err != nil {
		return fmt.Errorf("finding items: %w", err)
	}
	for _, id := range found {
		r.present[id] = true
	}
	return nil
}

// Two servers can first number a series in different orders and mint the
// same content ID for different episodes. The first provider ID both know
// decides, starting with TMDB when an episode order records its numbering:
// metadata refreshes infer the others from dates and numbers, so one that
// moved must not undo a match. A series in TMDB's default order records no
// numbering, so a moved TVDB ID can still leave its episode unmatched.
//
// Correcting a series to another show replaces its episodes' provider IDs.
// A watched episode whose generated ID or dead anchor stays is still the same
// row, so on the server that wrote the refs its content ID stands when the
// series' IDs disagree too.
func (r *itemResolver) checkEpisodeIDs(ctx context.Context, q queryer, sameServer bool) error {
	var ids []string
	for id, ref := range r.refs {
		if r.present[id] && ref.Kind == historyimport.KindEpisode && (ref.TVDBID != "" || ref.TMDBID != "" || ref.IMDbID != "") {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := q.Query(ctx, `
		SELECT e.content_id, COALESCE(e.provider_numbering, ''), e.tvdb_id, e.tmdb_id, e.imdb_id,
			COALESCE(s.tvdb_id, ''), COALESCE(s.tmdb_id, ''), COALESCE(s.imdb_id, '')
		FROM episodes e LEFT JOIN media_items s ON s.content_id = e.series_id
		WHERE e.content_id = ANY($1::text[])`, ids)
	if err != nil {
		return fmt.Errorf("checking episode IDs: %w", err)
	}
	defer rows.Close()
	r.conflicts = map[string]bool{}
	for rows.Next() {
		var id, numbering string
		var episode, series SeriesRef
		if err := rows.Scan(&id, &numbering, &episode.TVDBID, &episode.TMDBID, &episode.IMDbID, &series.TVDBID, &series.TMDBID, &series.IMDbID); err != nil {
			return err
		}
		ref := r.refs[id]
		if !providerIDsDisagree(SeriesRef{TVDBID: ref.TVDBID, TMDBID: ref.TMDBID, IMDbID: ref.IMDbID}, episode, numbering) ||
			sameServer && ref.Series != nil && providerIDsDisagree(*ref.Series, series, "") {
			continue
		}
		delete(r.present, id)
		r.conflicts[id] = true
	}
	if err := rows.Err(); err != nil || len(r.conflicts) == 0 {
		return err
	}
	return r.matchConflicts(ctx, q)
}

// providerIDsDisagree reports whether the first provider ID a and b both
// have differs: TMDB's when numbering names it, else in the order a
// series is matched by.
func providerIDsDisagree(a, b SeriesRef, numbering string) bool {
	if numbering == contentid.ProviderTMDB && a.TMDBID != "" && b.TMDBID != "" {
		return catalog.NormalizeTMDBID(a.TMDBID) != catalog.NormalizeTMDBID(b.TMDBID)
	}
	ids := func(r SeriesRef) map[string]string {
		return map[string]string{contentid.ProviderTVDB: r.TVDBID, contentid.ProviderTMDB: r.TMDBID, contentid.ProviderIMDB: r.IMDbID}
	}
	return catalog.IdentityProviderIDsContradict(historyimport.KindSeries, ids(a), ids(b))
}

// Provider disagreement is about identity, even when one candidate is
// outside all current libraries. Check eligibility only after matching.
func (r *itemResolver) matchConflicts(ctx context.Context, q queryer) error {
	var sources []string
	var records []historyimport.Record
	for source := range r.conflicts {
		ref := r.refs[source]
		for _, rec := range []historyimport.Record{{TVDBID: ref.TVDBID}, {TMDBID: ref.TMDBID}, {IMDbID: ref.IMDbID}} {
			if rec.TVDBID != "" || rec.TMDBID != "" || rec.IMDbID != "" {
				rec.Kind = historyimport.KindEpisode
				sources, records = append(sources, source), append(records, rec)
			}
		}
	}
	matches, err := historyimport.MatchAllForRestore(ctx, q, records)
	if err != nil {
		return fmt.Errorf("matching items: %w", err)
	}
	ambiguous := map[string]bool{}
	for i, source := range sources {
		if matches[i] == nil {
			continue
		}
		id := matches[i].MediaItemID
		if previous := r.matched[source]; previous != "" && previous != id {
			ambiguous[source] = true
		}
		r.matched[source] = id
	}
	for source := range ambiguous {
		delete(r.matched, source)
	}

	if r.scope == listedItems && len(r.matched) != 0 {
		listed, err := catalog.FilterListedContentIDs(ctx, q, slices.Collect(maps.Values(r.matched)), access.Scope{})
		if err != nil {
			return err
		}
		for source, id := range r.matched {
			if !listed[id] {
				delete(r.matched, source)
			}
		}
	}
	return nil
}

// matchAll handles missing ids. A conflicting episode already had its
// provider check and must never fall back to a number match.
func (r *itemResolver) matchAll(ctx context.Context, q queryer) error {
	var sources []string
	var records []historyimport.Record
	for _, source := range slices.Sorted(maps.Keys(r.refs)) {
		if r.present[source] || r.conflicts[source] {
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
