package abs

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// annotateListedItems applies a list's include=rssfeed and, for an
// administrator, include=share to books as Audiobookshelf's library item
// queries do: rssFeed (Feed.toOldJSONMinified) only on a book that has a
// feed, and mediaItemShare (the share or null) on every book.
func (h *Handler) annotateListedItems(ctx context.Context, a ctxAuth, include string, items []MinifiedLibraryItem) {
	withFeed := includeHas(include, "rssfeed")
	withShare := includeHas(include, "share") && h.isActingAdmin(ctx, a)
	if len(items) == 0 || (!withFeed && !withShare) {
		return
	}
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i] = it.ID
	}
	if withFeed {
		feeds := h.entityFeeds(ctx, FeedEntityLibraryItem, ids)
		for i := range items {
			if f, ok := feeds[items[i].ID]; ok {
				m := rssFeedMinified(f)
				items[i].RSSFeed = &m
			}
		}
	}
	if withShare {
		shares := h.itemShares(ctx, ids)
		for i := range items {
			items[i].MediaItemShare = json.RawMessage("null")
			if s, ok := shares[items[i].ID]; ok {
				items[i].MediaItemShare, _ = json.Marshal(mediaItemShareToJSON(s))
			}
		}
	}
}

// seriesFeeds returns, for a series list's include=rssfeed, the minified
// feed of each series that has one the caller may see (feedVisibleTo).
func (h *Handler) seriesFeeds(ctx context.Context, a ctxAuth, access catalog.AccessFilter, include []string, ids []string) map[string]json.RawMessage {
	if !slices.Contains(include, "rssfeed") {
		return nil
	}
	out := map[string]json.RawMessage{}
	for id, f := range h.entityFeeds(ctx, FeedEntitySeries, ids) {
		if h.feedVisibleTo(ctx, a, access, f) {
			out[id], _ = json.Marshal(rssFeedMinified(f))
		}
	}
	return out
}

// seriesFeed is a series' minified feed for its detail's include=rssfeed,
// or null.
func (h *Handler) seriesFeed(ctx context.Context, a ctxAuth, access catalog.AccessFilter, id string) json.RawMessage {
	if b, ok := h.seriesFeeds(ctx, a, access, []string{"rssfeed"}, []string{id})[id]; ok {
		return b
	}
	return json.RawMessage("null")
}

// collectionFeed is a collection's full feed (Feed.toOldJSON) for
// include=rssfeed, or nil when it has none the caller may see
// (feedVisibleTo).
func (h *Handler) collectionFeed(ctx context.Context, a ctxAuth, access catalog.AccessFilter, collectionID string) *rssFeedJSON {
	f, ok := h.entityFeeds(ctx, FeedEntityCollection, []string{collectionID})[collectionID]
	if !ok || !h.feedVisibleTo(ctx, a, access, f) {
		return nil
	}
	full, err := h.rssFeedFull(ctx, f)
	if err != nil {
		return nil
	}
	return &full
}

// feedVisibleTo reports whether the caller may see the series or collection
// feed f. Its URLs need no sign-in and serve every book its owner may read,
// so a caller who may not read all of them (a profile with a maturity limit,
// or without one of the libraries) does not see it: it would hand them the
// books hidden from them. Audiobookshelf has no such narrower view. Acting
// administrators see every feed. An item feed needs no check: it serves the
// one book the caller is reading.
func (h *Handler) feedVisibleTo(ctx context.Context, a ctxAuth, access catalog.AccessFilter, f RSSFeed) bool {
	if h.isActingAdmin(ctx, a) {
		return true
	}
	owner, ok, err := h.ownerAccess(ctx, f.UserID, f.ProfileID)
	if err != nil || !ok {
		return false
	}
	src, found, err := h.loadFeedSource(ctx, f.UserID, f.ProfileID, f.EntityType, f.EntityID, owner)
	if err != nil || !found {
		return false
	}
	return h.allVisibleAudiobooks(ctx, access, src.bookIDs())
}

// allVisibleAudiobooks reports whether access may read every book in ids.
func (h *Handler) allVisibleAudiobooks(ctx context.Context, access catalog.AccessFilter, ids []string) bool {
	if len(ids) == 0 {
		return true
	}
	items, err := h.deps.MediaStore.GetAudiobooksByIDs(ctx, ids, access)
	if err != nil {
		slog.WarnContext(ctx, "abs feed visibility check failed", "component", "audiobooks", "err", err)
		return false
	}
	seen := make(map[string]bool, len(items))
	for _, it := range items {
		if it != nil {
			seen[it.ContentID] = true
		}
	}
	for _, id := range ids {
		if !seen[id] {
			return false
		}
	}
	return true
}

// bookIDs lists the content ids of the books a feed serves.
func (src feedSource) bookIDs() []string {
	ids := make([]string, len(src.books))
	for i, b := range src.books {
		ids[i] = b.item.ContentID
	}
	return ids
}
