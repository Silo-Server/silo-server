package tv

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// Within this request seek past every scanned definition, including those
// the viewer cannot use. Across requests resume after the last visible row,
// so a change to a previous Smart collection never shifts a later page.
func (s *PersonalService) collectionOptions(ctx context.Context, v viewer, q PersonalOptionsQuery) ([]PersonalOption, error) {
	var owned userstore.OwnedCollectionSources
	if q.Kind == "personal_collection" {
		if s.stores == nil {
			return nil, userstore.ErrCollectionPagingUnsupported
		}
		store, err := s.stores.ForUser(ctx, v.userID)
		if err != nil {
			return nil, err
		}
		var ok bool
		owned, ok = store.(userstore.OwnedCollectionSources)
		if !ok {
			return nil, userstore.ErrCollectionPagingUnsupported
		}
		if _, ok := store.(userstore.CollectionItemsPager); !ok {
			return nil, userstore.ErrCollectionPagingUnsupported
		}
	}
	page := make([]PersonalOption, 0, q.Limit+1)
	after := q.After
	for len(page) <= q.Limit {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// Avoid evaluating Smart definitions beyond the one-row lookahead
		// even when earlier windows contained some unusable sources.
		batch := q.Limit + 1 - len(page)
		if owned != nil {
			collections, err := owned.ListOwnedCollectionSources(ctx, v.profileID, q.Search, after, batch)
			if err != nil {
				return nil, err
			}
			for _, c := range collections {
				if c.CreatorProfileID != v.profileID {
					continue
				}
				if _, err := personalTitleSource(c.CollectionType, []byte(c.QueryDefinition), fieldPersonalCollections); err != nil {
					continue
				}
				page = append(page, collectionOption(q.Kind, c.ID, c.Name, c.CollectionType))
			}
			if len(collections) < batch {
				break
			}
			last := collections[len(collections)-1]
			after = userstore.CollectionSourcePosition{ID: last.ID, Name: last.Name}
		} else {
			options, next, err := s.libraryCollectionOptions(ctx, v.filter, q.Search, after, batch)
			if err != nil {
				return nil, err
			}
			page = append(page, options...)
			if next.ID == "" {
				break
			}
			after = next
		}
	}
	return page, nil
}

func collectionOption(kind, id, label, collectionType string) PersonalOption {
	if catalog.IsSyncableType(collectionType) {
		collectionType = "synced"
	}
	return PersonalOption{Kind: kind, ID: id, Label: label, CollectionType: collectionType}
}

func (s *PersonalService) libraryCollectionOptions(ctx context.Context, filter catalog.AccessFilter, search string, after userstore.CollectionSourcePosition, limit int) ([]PersonalOption, userstore.CollectionSourcePosition, error) {
	where, args := optionTitles(filter)
	n := len(args)
	query := fmt.Sprintf(`SELECT c.id, c.title, c.collection_type, c.visibility, c.library_id,
			ARRAY(SELECT l.library_id FROM library_collection_libraries l WHERE l.collection_id=c.id),
			CASE WHEN c.collection_type='smart' THEN c.query_definition END
		FROM library_collections c
		WHERE c.visibility='visible' AND (c.id=$%[1]d OR strpos(lower(c.title),lower($%[1]d))>0)
			AND ($%[3]d = '' OR (c.id <> $%[1]d, lower(c.title), c.id) > ($%[3]d <> $%[1]d, lower($%[4]d), $%[3]d))
			AND (c.collection_type='smart' OR EXISTS (
				SELECT 1 FROM library_collection_items i JOIN media_items mi ON mi.content_id=i.media_item_id
				WHERE i.collection_id=c.id AND %[2]s))
		ORDER BY (c.id <> $%[1]d), lower(c.title), c.id LIMIT $%[5]d`,
		n+1, where, n+2, n+3, n+4)
	collections, err := queryAll(ctx, s.repo.db, func(row pgx.CollectableRow) (models.LibraryCollection, error) {
		var c models.LibraryCollection
		err := row.Scan(&c.ID, &c.Title, &c.CollectionType, &c.Visibility, &c.LibraryID, &c.LibraryIDs, &c.QueryDefinition)
		return c, err
	}, query, append(args, search, after.ID, after.Name, limit)...)
	var next userstore.CollectionSourcePosition
	if err != nil {
		return nil, next, err
	}
	var options []PersonalOption
	smart := make(map[string]catalog.TitleCollection)
	for _, c := range collections {
		if len(c.LibraryIDs) == 0 && c.LibraryID > 0 {
			c.LibraryIDs = []int{c.LibraryID}
		}
		if !catalog.CanAccessLibraryCollection(&c, filter) {
			continue
		}
		source, err := personalTitleSource(c.CollectionType, c.QueryDefinition, fieldSourceCollections)
		if err != nil {
			continue
		}
		if source.Smart != nil {
			smart[c.ID] = source
		}
		options = append(options, collectionOption("library_collection", c.ID, c.Title, c.CollectionType))
	}
	if len(smart) > 0 {
		matches, err := personalTitles(filter).MatchingTitleCollections(ctx, s.repo.db, smart, filter)
		if err != nil {
			return nil, next, err
		}
		options = slices.DeleteFunc(options, func(c PersonalOption) bool {
			return catalog.IsLiveQueryType(c.CollectionType) && !matches[c.ID]
		})
	}
	if len(collections) == limit {
		last := collections[len(collections)-1]
		next = userstore.CollectionSourcePosition{ID: last.ID, Name: last.Title}
	}
	return options, next, nil
}
