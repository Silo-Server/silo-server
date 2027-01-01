package tv

import (
	"context"
	"errors"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/librarykind"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// personalCandidates runs before the TV write transaction. The PostgreSQL
// user store checks out its own connection for each page. A revision change
// invalidates the whole selection, including any other sources already read.
func (s *PersonalService) personalCandidates(ctx context.Context, scope access.Scope, content Content, ordering RuleOrdering) ([]Candidate, error) {
	if scope.UserID <= 0 || scope.ProfileID == "" || (s.stores == nil && len(content.Sources.PersonalCollectionIDs) != 0) {
		return nil, ErrNotFound
	}
	if content.IsEmpty() {
		return nil, nil
	}
	filter := personalFilter(scope)
	if err := s.checkPersonalReferences(ctx, content, filter); err != nil {
		return nil, err
	}
	for range 2 {
		files, err := s.selectPersonalFiles(ctx, scope, content, ordering, filter)
		switch {
		case errors.Is(err, userstore.ErrCollectionChanged):
			continue
		case errors.Is(err, userstore.ErrCollectionNotFound):
			return nil, ErrNotFound
		default:
			return files, err
		}
	}
	return nil, ErrPersonalBusy
}

func personalFilter(scope access.Scope) catalog.AccessFilter {
	return catalog.AccessFilter{
		AllowedLibraryIDs: scope.AllowedLibraryIDs, DisabledLibraryIDs: scope.DisabledLibraryIDs,
		MaturityLimits: scope.MaturityLimits, MaxPlaybackQuality: scope.MaxPlaybackQuality,
	}
}

// storedCandidates selects a saved channel's files. Unlike a new or edited
// rule, one that names something deleted since, or no longer the owner's to
// see, goes on with what is left, as a server channel does.
func (s *PersonalService) storedCandidates(ctx context.Context, scope access.Scope, content Content, ordering RuleOrdering) ([]Candidate, error) {
	files, err := s.personalCandidates(ctx, scope, content, ordering)
	if !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrInvalidInput) {
		return files, err
	}
	left, ok, leftErr := s.withoutGoneSources(ctx, scope, content)
	if leftErr != nil {
		return nil, leftErr
	}
	if !ok {
		return nil, err
	}
	return s.personalCandidates(ctx, scope, left, ordering)
}

// withoutGoneSources drops each library and source a saved rule can no longer
// use. It reports false when it drops none, and when going on would select
// more than the rule did: its last library or source is gone, or every source
// has to match.
func (s *PersonalService) withoutGoneSources(ctx context.Context, scope access.Scope, content Content) (Content, bool, error) {
	filter := personalFilter(scope)
	var failed error
	usable := func(err error) bool {
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrInvalidInput) || errors.Is(err, userstore.ErrCollectionNotFound) {
			return false
		}
		failed = errors.Join(failed, err)
		return true
	}
	named, libraries := content.Sources, content.LibraryIDs()
	content.Sources.SeriesIDs = keepIDs(named.SeriesIDs, func(id string) bool {
		return usable(s.checkPersonalReferences(ctx, Content{Sources: ContentSources{SeriesIDs: []string{id}}}, filter))
	})
	content.Sources.LibraryCollectionIDs = keepIDs(named.LibraryCollectionIDs, func(id string) bool {
		_, err := s.personalLibrarySources(ctx, []string{id}, filter)
		return usable(err)
	})
	content.Sources.PersonalCollectionIDs = keepIDs(named.PersonalCollectionIDs, func(id string) bool {
		versions, err := s.personalVersions(ctx, scope, ContentSources{PersonalCollectionIDs: []string{id}})
		if err == nil && versions[0] != 0 {
			_, err = s.ownedSources(ctx, scope, []string{id}, versions)
		} else if err == nil {
			err = ErrNotFound
		}
		return usable(err)
	})
	if len(libraries) != 0 {
		narrowed := *content.Filter
		narrowed.LibraryIDs = keepIDs(libraries, func(id int) bool {
			return usable(s.checkPersonalReferences(ctx, Content{Filter: &catalog.QueryDefinition{LibraryIDs: []int{id}}}, filter))
		})
		content.Filter = &narrowed
	}
	if failed != nil {
		return Content{}, false, failed
	}
	goneSources := content.Sources.count() != named.count()
	goneLibraries := len(content.LibraryIDs()) != len(libraries)
	widens := goneSources && (content.Sources.empty() || named.Match == matchAll) ||
		goneLibraries && len(content.LibraryIDs()) == 0
	return content, (goneSources || goneLibraries) && !widens, nil
}

func keepIDs[T any](ids []T, usable func(T) bool) []T {
	return slices.DeleteFunc(slices.Clone(ids), func(id T) bool { return !usable(id) })
}

// Check each explicit id independently of the channel's other sources or
// filters. An inaccessible id in an "any" selection must still be refused.
func (s *PersonalService) checkPersonalReferences(ctx context.Context, content Content, filter catalog.AccessFilter) error {
	if ids := content.LibraryIDs(); len(ids) != 0 {
		allowed, _ := filter.LibraryScope(ids)
		if len(allowed) != len(ids) {
			return ErrNotFound
		}
		kinds, err := queryAll(ctx, s.repo.db, pgx.RowTo[string], `SELECT type FROM media_folders WHERE enabled AND id = ANY($1)`, ids)
		if err != nil {
			return err
		}
		if len(kinds) != len(ids) {
			return ErrNotFound
		}
		for _, kind := range kinds {
			if !librarykind.IsMovie(kind) && !librarykind.IsTV(kind) && !librarykind.IsMixed(kind) {
				return ErrNotFound
			}
		}
	}
	if ids := content.Sources.SeriesIDs; len(ids) != 0 {
		sel := catalog.TitleSelection{Types: []string{ScopeEpisodes}, ContentIDs: ids, Access: filter}
		known, err := personalTitles(filter).SelectTitleIDs(ctx, s.repo.db, sel, len(ids))
		if err != nil {
			return err
		}
		if len(known) != len(ids) {
			return ErrNotFound
		}
	}
	return nil
}

// Count only titles with a schedulable version against the channel limit.
// The lateral file read applies the same policy before choosing the oldest.
func personalTitles(filter catalog.AccessFilter) *catalog.QueryExecutor {
	where, args := candidateFileAccess(filter, nil)
	return &catalog.QueryExecutor{SourceArgs: args, SourceWhere: `
		(mi.type = 'movie' AND EXISTS (
			SELECT 1 FROM media_files mf WHERE mf.content_id = mi.content_id
			AND mf.episode_id IS NULL AND ` + where + `))
		OR (mi.type = 'series' AND EXISTS (
			SELECT 1 FROM episodes ep JOIN media_files mf ON mf.episode_id = ep.content_id
			WHERE ep.series_id = mi.content_id AND NOT ep.unlisted AND ` + where + `))`}
}

func (s *PersonalService) selectPersonalFiles(ctx context.Context, scope access.Scope, content Content, ordering RuleOrdering, filter catalog.AccessFilter) ([]Candidate, error) {
	before, err := s.personalVersions(ctx, scope, content.Sources)
	if err != nil {
		return nil, err
	}
	if slices.Contains(before, 0) {
		return nil, ErrNotFound
	}
	sel := content.selection()
	sel.Access = filter
	library, err := s.personalLibrarySources(ctx, sel.CollectionIDs, filter)
	if err != nil {
		return nil, err
	}
	owned, err := s.ownedSources(ctx, scope, content.Sources.PersonalCollectionIDs, before[len(sel.CollectionIDs):])
	if err != nil {
		return nil, err
	}
	// The server selector resolves unscoped library ids. Only use the
	// collections whose visibility and definition we checked here.
	sel.CollectionIDs = nil
	sel.Collections = append(library, owned...)
	if ordering == RuleOrderingCollection && (len(sel.Collections) != 1 || len(sel.ContentIDs) != 0 || sel.Collections[0].Smart != nil) {
		return nil, &FieldError{Field: fieldOrdering, Detail: "collection_order needs one manual or synced collection as the only source"}
	}

	fileFilter := filter
	if len(content.LibraryIDs()) != 0 {
		// Channel library choices narrow the collection's members after
		// the collection has applied its own scope, sort and limit.
		sel.CollectionSource = personalTitles(filter)
		fileFilter.AllowedLibraryIDs = content.LibraryIDs()
	}
	ids, err := personalTitles(fileFilter).SelectTitleIDs(ctx, s.repo.db, sel, s.candidates.limit)
	if err != nil {
		return nil, err
	}
	files, _, err := s.candidates.files(ctx, s.repo.db, ids, content, filter)
	if err != nil {
		return nil, err
	}
	if ordering == RuleOrderingCollection {
		c := sel.Collections[0]
		order := c.Members
		if c.StoredCollectionID != "" {
			order, err = queryAll(ctx, s.repo.db, pgx.RowTo[string], `
				SELECT media_item_id FROM library_collection_items
				WHERE collection_id = $1 AND media_item_id = ANY($2)
				ORDER BY position, media_item_id`, c.StoredCollectionID, ids)
			if err != nil {
				return nil, err
			}
		}
		rankCandidates(files, order)
	}
	after, err := s.personalVersions(ctx, scope, content.Sources)
	if err != nil {
		return nil, err
	}
	if !slices.Equal(before, after) {
		return nil, userstore.ErrCollectionChanged
	}
	return files, nil
}

func (s *PersonalService) personalLibrarySources(ctx context.Context, ids []string, filter catalog.AccessFilter) ([]catalog.TitleCollection, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	collections, err := queryAll(ctx, s.repo.db, func(row pgx.CollectableRow) (models.LibraryCollection, error) {
		var c models.LibraryCollection
		err := row.Scan(&c.ID, &c.LibraryID, &c.LibraryIDs, &c.Visibility, &c.CollectionType, &c.QueryDefinition)
		return c, err
	}, `SELECT c.id, c.library_id,
		ARRAY(SELECT l.library_id FROM library_collection_libraries l WHERE l.collection_id = c.id),
		c.visibility, c.collection_type, c.query_definition
		FROM library_collections c WHERE c.id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	if len(collections) != len(ids) {
		return nil, ErrNotFound
	}
	sources := make(map[string]catalog.TitleCollection, len(ids))
	for _, c := range collections {
		if len(c.LibraryIDs) == 0 && c.LibraryID > 0 {
			c.LibraryIDs = []int{c.LibraryID}
		}
		if !catalog.CanAccessLibraryCollection(&c, filter) {
			return nil, ErrNotFound
		}
		source, err := personalTitleSource(c.CollectionType, c.QueryDefinition, fieldSourceCollections)
		if err != nil {
			return nil, err
		}
		if source.Smart == nil {
			source.StoredCollectionID = c.ID
		}
		sources[c.ID] = source
	}
	// Discovery only offers server collections with a playable member.
	// Enforce that same boundary for direct IDs, independently of filters.
	matches, err := personalTitles(filter).MatchingTitleCollections(ctx, s.repo.db, sources, filter)
	if err != nil {
		return nil, err
	}
	if len(matches) != len(ids) {
		return nil, ErrNotFound
	}
	result := make([]catalog.TitleCollection, 0, len(ids))
	for _, id := range ids {
		result = append(result, sources[id])
	}
	return result, nil
}

func (s *PersonalService) ownedSources(ctx context.Context, scope access.Scope, ids []string, versions []int64) ([]catalog.TitleCollection, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	store, err := s.stores.ForUser(ctx, scope.UserID)
	if err != nil {
		return nil, err
	}
	pager, ok := store.(userstore.CollectionItemsPager)
	if !ok {
		return nil, userstore.ErrCollectionPagingUnsupported
	}
	sources := make([]catalog.TitleCollection, 0, len(ids))
	for i, id := range ids {
		c, err := store.GetCollection(ctx, id)
		if err != nil {
			return nil, err
		}
		if c == nil || c.CreatorProfileID != scope.ProfileID {
			return nil, ErrNotFound
		}
		source, err := personalTitleSource(c.CollectionType, []byte(c.QueryDefinition), fieldPersonalCollections)
		if err != nil {
			return nil, err
		}
		if source.Smart == nil {
			source.Members, err = personalMembers(ctx, pager, id, versions[i])
			if err != nil {
				return nil, err
			}
		}
		sources = append(sources, source)
	}
	return sources, nil
}

func personalTitleSource(kind string, raw []byte, field string) (catalog.TitleCollection, error) {
	if kind == "manual" || kind == "synced" || catalog.IsSyncableType(kind) {
		return catalog.TitleCollection{}, nil
	}
	if !catalog.IsLiveQueryType(kind) {
		return catalog.TitleCollection{}, ErrNotFound
	}
	def, err := catalog.ParseCatalogCollectionQueryDefinition(raw)
	video := def.MediaScope == "" || def.MediaScope == ScopeMovies || def.MediaScope == ScopeEpisodes || def.MediaScope == ScopeBoth
	if err != nil || !video || !def.HasCompleteRule() || def.IsPersonalized() {
		return catalog.TitleCollection{}, &FieldError{Field: field, Detail: "must name a movie or series collection with rules that do not depend on a viewer"}
	}
	def = catalog.ApplySmartCollectionItemLimit(def)
	return catalog.TitleCollection{Smart: &def}, nil
}

func personalMembers(ctx context.Context, pager userstore.CollectionItemsPager, id string, revision int64) ([]string, error) {
	opts := userstore.CollectionItemsPageOptions{Limit: 500, Revision: revision}
	var members []string
	for {
		page, err := pager.ListCollectionItemsPage(ctx, id, opts)
		if err != nil {
			return nil, err
		}
		if page.Revision != revision {
			return nil, userstore.ErrCollectionChanged
		}
		for _, item := range page.Items {
			members = append(members, item.MediaItemID)
		}
		if !page.HasMore {
			return members, nil
		}
		if len(page.Items) == 0 || len(members) >= maxListOrderItems {
			return nil, ErrPersonalCapacity
		}
		last := page.Items[len(page.Items)-1]
		opts.After = &userstore.CollectionItemPosition{Position: last.Position, MediaItemID: last.MediaItemID}
	}
}
