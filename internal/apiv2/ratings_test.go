package apiv2

import (
	"context"
	"net/http"
	"sort"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
)

type fakeRatings struct {
	ratings []catalogpkg.UserRating
	hidden  map[string]bool
	err     error
	limits  []int
	access  []catalogpkg.AccessFilter
}

// ratingKeyAfter reports whether the row sorts strictly after the key in
// (rated_at DESC, media_item_id DESC) order.
func ratingKeyAfter(row catalogpkg.UserRating, after catalogpkg.RatingKey) bool {
	if !row.RatedAt.Equal(after.RatedAt) {
		return row.RatedAt.Before(after.RatedAt)
	}
	return row.MediaItemID < after.MediaItemID
}

// ListRatingsPage answers the visible rows only, as the real store query
// does.
func (f *fakeRatings) ListRatingsPage(_ context.Context, userID int, profileID string, access catalogpkg.AccessFilter, after *catalogpkg.RatingKey, limit int) ([]catalogpkg.UserRating, error) {
	f.limits = append(f.limits, limit)
	f.access = append(f.access, access)
	if f.err != nil {
		return nil, f.err
	}
	var page []catalogpkg.UserRating
	for _, r := range f.ratings {
		if r.UserID != userID || r.ProfileID != profileID || f.hidden[r.MediaItemID] {
			continue
		}
		if after != nil && !ratingKeyAfter(r, *after) {
			continue
		}
		page = append(page, r)
	}
	sort.SliceStable(page, func(i, j int) bool {
		return ratingKeyAfter(page[j], catalogpkg.RatingKey{RatedAt: page[i].RatedAt, MediaItemID: page[i].MediaItemID})
	})
	if len(page) > limit {
		page = page[:limit]
	}
	return page, nil
}

func (f *fakeRatings) GetRating(_ context.Context, userID int, profileID, itemID string, access catalogpkg.AccessFilter) (catalogpkg.UserRating, bool, error) {
	f.access = append(f.access, access)
	if f.err != nil {
		return catalogpkg.UserRating{}, false, f.err
	}
	if f.hidden[itemID] {
		return catalogpkg.UserRating{}, false, &handlers.APIError{Status: http.StatusNotFound, Code: "not_found", Message: "Item not found"}
	}
	for _, r := range f.ratings {
		if r.UserID == userID && r.ProfileID == profileID && r.MediaItemID == itemID {
			return r, true, nil
		}
	}
	return catalogpkg.UserRating{}, false, nil
}

func (f *fakeRatings) SetRating(_ context.Context, userID int, profileID, itemID string, access catalogpkg.AccessFilter, rating int) error {
	panic("unused")
}

func (f *fakeRatings) DeleteRating(_ context.Context, userID int, profileID, itemID string) error {
	panic("unused")
}

func (f *fakeRatings) PatchRatings(ctx context.Context, userID int, profileID string, access catalogpkg.AccessFilter, set []catalogpkg.RatingBatchEntry, removeIDs []string) error {
	panic("unused")
}

func ratingRows() []catalogpkg.UserRating {
	return []catalogpkg.UserRating{
		{UserID: 1, ProfileID: "p-owner", MediaItemID: "movie:c", Score: 5 * 2, RatedAt: fixedTime()},
		{UserID: 1, ProfileID: "p-owner", MediaItemID: "movie:b", Score: 3 * 2, RatedAt: fixedTime().Add(-time.Hour)},
		{UserID: 1, ProfileID: "p-owner", MediaItemID: "movie:a", Score: 1 * 2, RatedAt: fixedTime().Add(-2 * time.Hour)},
		{UserID: 1, ProfileID: "p-other", MediaItemID: "movie:z", Score: 2 * 2, RatedAt: fixedTime()},
	}
}
