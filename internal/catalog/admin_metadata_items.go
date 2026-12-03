package catalog

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/access"
)

// AdminMetadataItemFilter narrows the Metadata Manager listing. Zero values
// do not filter.
type AdminMetadataItemFilter struct {
	// LibraryID keeps items present in that library.
	LibraryID int `json:",omitempty"`
	// Type is AdminCatalogTypeMovie or AdminCatalogTypeSeries.
	Type string `json:",omitempty"`
	// Search matches a case-insensitive substring of the title, sort title or
	// original title.
	Search string `json:",omitempty"`
	// Locked keeps items with a locked field on the item or, for a series, on
	// any of its seasons or episodes.
	Locked bool `json:",omitempty"`
	// MissingArtwork keeps items that lack a poster or backdrop or, for a
	// series, have a season without a poster or an episode without a still.
	MissingArtwork bool `json:",omitempty"`
	// CurationScope holds a delegated curator to titles whose every library
	// is one of theirs, the rule the item curation gate applies to an edit.
	// Nil, for an acting admin, and a nil LibraryIDs do not restrict.
	CurationScope *access.MetadataCurationScope `json:",omitempty"`
}

// AdminMetadataItemCursor is the keyset position after which a page starts.
type AdminMetadataItemCursor struct {
	SortKey   string `json:"k"`
	ContentID string `json:"id"`
}

// AdminMetadataItem is one movie or series present in an enabled library.
type AdminMetadataItem struct {
	ContentID  string
	Type       string
	Title      string
	Year       int
	Status     string
	LibraryIDs []int
	// PosterPath is the stored poster path; the caller resolves it for display.
	PosterPath string
	// LockCount counts the locked fields of the item and, for a series, of
	// its seasons and episodes.
	LockCount      int
	MissingArtwork bool
	// SortKey is the row's position in the listing order, for the next cursor.
	SortKey string
}

// AdminMetadataItemPage is one page in sort-key, content_id order.
type AdminMetadataItemPage struct {
	Items   []AdminMetadataItem
	HasMore bool
}

// adminMetadataNoArt is true when a stored artwork path names no image.
func adminMetadataNoArt(column string) string {
	return "COALESCE(" + column + ", '') IN ('', '-')"
}

// adminMetadataEpisodeHeld holds when a library has a present file serving
// episode e: one linked to it, or a multi-episode file linked to an earlier
// episode whose range spans it, in an enabled library. libraryArg limits it
// to that library when it names one. Missing artwork counts only seasons and episodes the library
// holds: a provider lists every episode of a show, most with no still yet.
func adminMetadataEpisodeHeld(libraryArg string) string {
	// Only enabled libraries hold a file: a disabled one serves nothing.
	inLibrary := ` AND EXISTS (SELECT 1 FROM media_folders hf WHERE hf.id = mf.media_folder_id AND hf.enabled)`
	if libraryArg != "" {
		inLibrary += ` AND mf.media_folder_id = ` + libraryArg
	}
	return `(EXISTS (SELECT 1 FROM media_files mf WHERE mf.episode_id = e.content_id AND mf.missing_since IS NULL` + inLibrary + `)
		OR EXISTS (SELECT 1 FROM episodes covered` + spannedEpisodeJoin("AND mf.missing_since IS NULL"+inLibrary) + `
			WHERE covered.content_id = e.content_id))`
}

// adminMetadataLocked holds when the item, or a season or episode of a
// series, has a locked field.
const adminMetadataLocked = `(cardinality(mi.locked_fields) > 0
	OR EXISTS (SELECT 1 FROM seasons s WHERE s.series_id = mi.content_id AND cardinality(s.locked_fields) > 0)
	OR EXISTS (SELECT 1 FROM episodes e WHERE e.series_id = mi.content_id AND cardinality(e.locked_fields) > 0))`

// adminMetadataMissingArtwork holds when the item lacks a poster or backdrop
// or, for a series, a held season lacks a poster or a held episode a still;
// see adminMetadataEpisodeHeld for libraryArg.
func adminMetadataMissingArtwork(libraryArg string) string {
	held := adminMetadataEpisodeHeld(libraryArg)
	return `(` + adminMetadataNoArt("mi.poster_path") + ` OR ` + adminMetadataNoArt("mi.backdrop_path") + `
	OR EXISTS (SELECT 1 FROM seasons s WHERE s.series_id = mi.content_id AND ` + adminMetadataNoArt("s.poster_path") + `
		AND EXISTS (SELECT 1 FROM episodes e WHERE e.series_id = s.series_id AND e.season_number = s.season_number AND ` + held + `))
	OR EXISTS (SELECT 1 FROM episodes e WHERE e.series_id = mi.content_id AND ` + adminMetadataNoArt("e.still_path") + ` AND ` + held + `))`
}

// ListAdminMetadataItems reads one page of movies and series present in an
// enabled library, ordered by title sort key then content_id, after the given
// position.
func (r *ItemRepository) ListAdminMetadataItems(ctx context.Context, filter AdminMetadataItemFilter, after *AdminMetadataItemCursor, limit int) (AdminMetadataItemPage, error) {
	page := AdminMetadataItemPage{Items: []AdminMetadataItem{}}
	if r == nil || r.pool == nil {
		return page, errors.New("listing admin metadata items: item repository has no database pool")
	}
	if limit <= 0 {
		return page, errors.New("listing admin metadata items: limit must be positive")
	}
	types := []string{AdminCatalogTypeMovie, AdminCatalogTypeSeries}
	switch filter.Type {
	case "":
	case AdminCatalogTypeMovie, AdminCatalogTypeSeries:
		types = []string{filter.Type}
	default:
		return page, fmt.Errorf("listing admin metadata items: unknown type %q", filter.Type)
	}

	args := []any{types, limit + 1}
	bind := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}
	conditions := []string{"mi.type = ANY($1::text[])", "m.library_ids IS NOT NULL"}
	// libraryArg is the selected library, which also scopes which episodes
	// count toward missing artwork.
	libraryArg := ""
	if filter.LibraryID > 0 {
		libraryArg = bind(filter.LibraryID) + "::int"
		conditions = append(conditions, `EXISTS (SELECT 1 FROM media_item_libraries sel
			JOIN media_folders sf ON sf.id = sel.media_folder_id AND sf.enabled
			WHERE sel.content_id = mi.content_id AND sel.media_folder_id = `+libraryArg+`)`)
	}
	if search := strings.TrimSpace(filter.Search); search != "" {
		pattern := bind("%" + escapeLikeLiteral(search) + "%")
		conditions = append(conditions, "(mi.title ILIKE "+pattern+` ESCAPE '\' OR mi.sort_title ILIKE `+pattern+
			` ESCAPE '\' OR mi.original_title ILIKE `+pattern+` ESCAPE '\')`)
	}
	if scope := filter.CurationScope; scope != nil && scope.LibraryIDs != nil {
		conditions = append(conditions, `NOT EXISTS (SELECT 1 FROM media_item_libraries own
			WHERE own.content_id = mi.content_id AND own.media_folder_id <> ALL(`+bind(scope.LibraryIDs)+`::int[]))`)
	}
	if filter.Locked {
		conditions = append(conditions, adminMetadataLocked)
	}
	if filter.MissingArtwork {
		conditions = append(conditions, adminMetadataMissingArtwork(libraryArg))
	}
	if after != nil {
		conditions = append(conditions, "("+sortTitleKeyExpr+", mi.content_id) > ("+bind(after.SortKey)+", "+bind(after.ContentID)+")")
	}

	// The filters use the EXISTS forms, which stop at the first hit; the
	// exact lock count and the missing-artwork fact are worked out only for
	// the rows of the page. A movie has no seasons or episodes, so the series
	// terms are zero for it.
	query := `SELECT mi.content_id, mi.type, mi.title, COALESCE(mi.year, 0), mi.status, page.library_ids,
			COALESCE(mi.poster_path, ''), page.sort_key,
			cardinality(mi.locked_fields)
				+ COALESCE((SELECT sum(cardinality(s.locked_fields)) FROM seasons s WHERE s.series_id = mi.content_id), 0)
				+ COALESCE((SELECT sum(cardinality(e.locked_fields)) FROM episodes e WHERE e.series_id = mi.content_id), 0),
			` + adminMetadataMissingArtwork(libraryArg) + `
		FROM (
			SELECT mi.content_id, m.library_ids, ` + sortTitleKeyExpr + ` AS sort_key
			FROM media_items mi
			CROSS JOIN LATERAL (
				SELECT array_agg(l.media_folder_id ORDER BY l.media_folder_id) AS library_ids
				FROM media_item_libraries l JOIN media_folders f ON f.id = l.media_folder_id AND f.enabled
				WHERE l.content_id = mi.content_id
			) m
			WHERE ` + strings.Join(conditions, " AND ") + `
			ORDER BY sort_key, mi.content_id
			LIMIT $2
		) page
		JOIN media_items mi ON mi.content_id = page.content_id
		ORDER BY page.sort_key, page.content_id`

	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return page, fmt.Errorf("listing admin metadata items: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var item AdminMetadataItem
		if err := rows.Scan(&item.ContentID, &item.Type, &item.Title, &item.Year, &item.Status, &item.LibraryIDs,
			&item.PosterPath, &item.SortKey, &item.LockCount, &item.MissingArtwork); err != nil {
			return page, fmt.Errorf("scanning admin metadata item: %w", err)
		}
		page.Items = append(page.Items, item)
	}
	if err := rows.Err(); err != nil {
		return page, fmt.Errorf("listing admin metadata items: %w", err)
	}
	if len(page.Items) > limit {
		page.Items, page.HasMore = page.Items[:limit], true
	}
	return page, nil
}
