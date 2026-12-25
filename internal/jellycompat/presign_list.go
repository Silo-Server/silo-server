package jellycompat

import (
	"context"
	"log/slog"
	"slices"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/ctxerr"
)

// presignCompatListItems presigns every list item's poster/backdrop/logo/still
// image using exactly four batched PresignImageURLsWithExpiry calls (one per
// image type) for the whole page, independent of item count, and loads the
// page's backdrops after the primary with one query. Each call dedupes
// its paths and singleflights the underlying plugin resolution, so a 40-item
// rail costs four resolver invocations instead of 4×40. This is the single
// shared implementation for both directContentService and ItemsHandler; do not
// reintroduce a per-item presign body.
func presignCompatListItems(ctx context.Context, detailSvc *catalog.DetailService, items []upstreamListItem) {
	if len(items) == 0 {
		return
	}
	// One batch of links shares one deadline, so a whole library takes several.
	if len(items) > compatBrowseMaxLimit {
		for page := range slices.Chunk(items, compatBrowseMaxLimit) {
			presignCompatListItems(ctx, detailSvc, page)
		}
		return
	}
	for i := range items {
		ensureListItemImagePaths(&items[i])
	}
	if detailSvc == nil {
		return
	}
	attachEpisodeStills(ctx, detailSvc, items)

	posterURLs := detailSvc.PresignImageURLsWithExpiry(ctx, collectImagePaths(items, func(item upstreamListItem) string { return item.PosterURL }), "poster", compatCardImageSize)
	backdropURLs := detailSvc.PresignImageURLsWithExpiry(ctx, collectImagePaths(items, func(item upstreamListItem) string { return item.BackdropURL }), "backdrop", compatCardImageSize)
	logoURLs := detailSvc.PresignImageURLsWithExpiry(ctx, collectImagePaths(items, func(item upstreamListItem) string { return item.LogoURL }), "logo", compatCardImageSize)
	stillURLs := detailSvc.PresignImageURLsWithExpiry(ctx, collectImagePaths(items, func(item upstreamListItem) string { return item.StillURL }), "still", compatCardImageSize)

	for i := range items {
		items[i].PosterURL = resolvedListImageURL(posterURLs, items[i].PosterURL)
		items[i].BackdropURL = resolvedListImageURL(backdropURLs, items[i].BackdropURL)
		items[i].LogoURL = resolvedListImageURL(logoURLs, items[i].LogoURL)
		items[i].StillURL = resolvedListImageURL(stillURLs, items[i].StillURL)
	}
	attachListExtraBackdrops(ctx, detailSvc, items)
}

// attachListExtraBackdrops gives each movie and series on the page the cached
// paths of its backdrops after the primary, which become BackdropImageTags[1:].
// Their URLs are presigned only when a client asks for one.
func attachListExtraBackdrops(ctx context.Context, detailSvc *catalog.DetailService, items []upstreamListItem) {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		if item.Type == compatMovieType || item.Type == compatSeriesType {
			ids = append(ids, item.ContentID)
		}
	}
	if len(ids) == 0 {
		return
	}
	paths, err := detailSvc.ExtraBackdropPaths(ctx, ids)
	if err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "jellycompat: loading item backdrops failed; advertising the primary only", "component", "jellycompat", "error", err)
		return
	}
	for i := range items {
		items[i].ExtraBackdropPaths = paths[items[i].ContentID]
	}
}

// episodeStillSource reads episodes' own stills; the detail service in
// production.
type episodeStillSource interface {
	EpisodeStillPaths(ctx context.Context, contentIDs []string) (map[string]string, error)
}

// attachEpisodeStills gives each episode row that carries no still its stored
// still path. The catalog's episode rows carry the season or series poster as
// their poster and no still, while the episode's Primary image route shows the
// still, so the row's Primary tag must name the still. A failed read leaves the
// rows without one: their tags then name the series backdrop and are revalidated.
func attachEpisodeStills(ctx context.Context, source episodeStillSource, items []upstreamListItem) {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		if item.Type == compatEpisodeType && item.StillPath == "" {
			ids = append(ids, item.ContentID)
		}
	}
	if len(ids) == 0 {
		return
	}
	stills, err := source.EpisodeStillPaths(ctx, ids)
	if err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "jellycompat: loading episode stills failed; episode rows tag their series backdrop", "component", "jellycompat", "error", err)
		return
	}
	for i := range items {
		if items[i].Type == compatEpisodeType && items[i].StillPath == "" {
			items[i].StillPath = stills[items[i].ContentID]
		}
	}
}

// ensureListItemImagePaths mirrors each presign-source URL into its retained
// *Path field so image tags survive after the URL has been rewritten to a
// resolved value.
func ensureListItemImagePaths(item *upstreamListItem) {
	if item.PosterPath == "" {
		item.PosterPath = item.PosterURL
	}
	if item.BackdropPath == "" {
		item.BackdropPath = item.BackdropURL
	}
	if item.LogoPath == "" {
		item.LogoPath = item.LogoURL
	}
	if item.StillPath == "" {
		item.StillPath = item.StillURL
	}
}

// collectImagePaths returns the de-duplicated, non-empty image paths picked from
// items in first-seen order, ready for a single batched presign call. It is
// generic so list items, seasons, and episodes share one collection routine.
func collectImagePaths[T any](items []T, pick func(T) string) []string {
	paths := make([]string, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		path := pick(item)
		if path == "" {
			continue
		}
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		paths = append(paths, path)
	}
	return paths
}

// resolvedListImageURL looks up a presigned URL by its original input path,
// returning "" for empty or unresolved paths (matching the singular presign
// behavior for those cases).
func resolvedListImageURL(resolved map[string]catalog.ResolvedImageURL, path string) string {
	if path == "" {
		return ""
	}
	if value, ok := resolved[path]; ok {
		return value.URL
	}
	return ""
}
