package catalog

import (
	"context"
	"strings"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/ratingsources"
)

// ratingSortSources maps each sort field that orders by a rating an
// administrator can hide to that rating's source. It is the one list of "sorts
// that reveal a rating": every reader that picks an order for the viewer asks
// it, so the lists cannot drift apart.
var ratingSortSources = map[string]string{
	querySortRatingRTCritic:   models.RatingSourceRTCritic,
	querySortRatingRTAudience: models.RatingSourceRTAudience,
}

// isRatingSort reports whether field orders by a rating an administrator can
// hide, whether or not the selection hides it now.
func isRatingSort(field string) bool {
	_, ok := ratingSortSources[field]
	return ok
}

// HiddenRatingSort reports whether field orders by a rating that clients are
// not shown under sel. A field that is no rating sort is never hidden.
func HiddenRatingSort(sel ratingsources.Selection, field string) bool {
	source, ok := ratingSortSources[field]
	return ok && !sel.Shows(source)
}

// SortShown reports whether qs may order a list a client receives: it names a
// sort the query vocabulary knows and is not by a rating sel hides. An unset or
// unknown sort is not shown.
func SortShown(sel ratingsources.Selection, qs QuerySort) bool {
	field := strings.ToLower(strings.TrimSpace(qs.Field))
	if _, known := querySortDefs[field]; !known {
		return false
	}
	return !HiddenRatingSort(sel, field)
}

// ratingFallbackSort is the order a list takes when the sort chosen for it is
// by a hidden rating: the order a query gets when it names no sort, newest
// first (defaultSortField, and the field's default order).
func ratingFallbackSort() QuerySort {
	return QuerySort{Field: defaultSortField, Order: querySortDefs[defaultSortField].defaultOrder}
}

// WithRatingSources makes the resolver skip a collection or personal-list sort
// by a rating the policy's selection hides. Without a policy the resolver
// reads the zero selection, which shows only IMDb and TMDB, so it fails closed
// and skips every optional-rating sort.
func (r *CatalogResolver) WithRatingSources(policy *ratingsources.Policy) *CatalogResolver {
	if r == nil {
		return nil
	}
	r.ratingPolicy = policy
	return r
}

// ratingSelection returns the rating sources clients are shown, reading the
// policy only when one of the candidate sorts is by an optional rating: every
// other sort is shown whatever the selection, so most reads never touch it.
func (r *CatalogResolver) ratingSelection(ctx context.Context, candidates ...QuerySort) ratingsources.Selection {
	return RatingSelection(ctx, r.ratingPolicy, candidates...)
}

// RatingSelection returns the rating sources clients are shown, reading policy
// only when one of the candidate sorts is by an optional rating. A nil policy
// shows only IMDb and TMDB, so a reader built without one skips every such
// sort.
func RatingSelection(ctx context.Context, policy *ratingsources.Policy, candidates ...QuerySort) ratingsources.Selection {
	for _, qs := range candidates {
		if isRatingSort(strings.ToLower(strings.TrimSpace(qs.Field))) {
			return policy.Selection(ctx)
		}
	}
	return ratingsources.Selection{}
}

// LibraryCollectionRatingSelection returns the rating sources clients are
// shown, for a reader that resolves c's membership (ResolveLibraryCollectionMembership)
// without a resolver. It reads policy only when c's default or own sort is by
// an optional rating. A nil policy shows only IMDb and TMDB.
func LibraryCollectionRatingSelection(ctx context.Context, policy *ratingsources.Policy, c *models.LibraryCollection) ratingsources.Selection {
	if c == nil {
		return ratingsources.Selection{}
	}
	defaultSort, _ := ParseCollectionDefaultSort(c.SortConfig, false)
	return RatingSelection(ctx, policy, defaultSort, LibraryCollectionOwnSort(c))
}
