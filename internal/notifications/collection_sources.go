package notifications

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

func (s *interestTrackingStore) ListOwnedCollectionSources(ctx context.Context, profileID, search string, after userstore.CollectionSourcePosition, limit int) ([]userstore.Collection, error) {
	sources, ok := s.UserStore.(userstore.OwnedCollectionSources)
	if !ok {
		return nil, userstore.ErrCollectionPagingUnsupported
	}
	return sources.ListOwnedCollectionSources(ctx, profileID, search, after, limit)
}
