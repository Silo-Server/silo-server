package catalog

import (
	"context"
	"maps"
	"strings"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// HistoryDisplayEntry is one history row mapped to the card it belongs to:
// the display id the card is rendered from and that row's watch.
type HistoryDisplayEntry struct {
	DisplayID string
	Entry     userstore.WatchHistoryEntry
}

// ResolveHistoryDisplayRows maps every history row to the card it belongs
// to, in input order, without collapsing repeats of a card. A play of an episode
// belongs to its series, and one of an audiobook or ebook to its book.
func ResolveHistoryDisplayRows(ctx context.Context, entries []userstore.WatchHistoryEntry, episodeRepo *EpisodeRepository) ([]HistoryDisplayEntry, error) {
	displayByID := make(map[string]string)
	if episodeRepo != nil {
		itemIDs := make([]string, 0, len(entries))
		seen := make(map[string]struct{}, len(entries))
		for _, entry := range entries {
			mediaItemID := strings.TrimSpace(entry.MediaItemID)
			if mediaItemID == "" {
				continue
			}
			if _, ok := seen[mediaItemID]; ok {
				continue
			}
			seen[mediaItemID] = struct{}{}
			itemIDs = append(itemIDs, mediaItemID)
		}

		episodes, err := episodeRepo.GetByIDs(ctx, itemIDs)
		if err != nil {
			return nil, err
		}
		for _, episode := range episodes {
			if episode == nil {
				continue
			}
			if seriesID := strings.TrimSpace(episode.SeriesID); seriesID != "" {
				displayByID[episode.ContentID] = seriesID
			}
		}
		books, err := BooksOfEditions(ctx, episodeRepo.pool, itemIDs)
		if err != nil {
			return nil, err
		}
		maps.Copy(displayByID, books)
	}

	rows := make([]HistoryDisplayEntry, 0, len(entries))
	for _, entry := range entries {
		displayID := strings.TrimSpace(entry.MediaItemID)
		if parentID, ok := displayByID[displayID]; ok {
			displayID = parentID
		}
		if displayID == "" {
			continue
		}
		rows = append(rows, HistoryDisplayEntry{DisplayID: displayID, Entry: entry})
	}
	return rows, nil
}

// HistoryDisplayGroups expands candidate display IDs to their constituent
// history IDs in one catalog query. Movies retain their own ID; a series also
// includes every episode and a book every edition, so a watch outside the raw page
// can be its witness.
func HistoryDisplayGroups(ctx context.Context, display []HistoryDisplayEntry, episodes *EpisodeRepository) (map[string][]string, error) {
	groups := make(map[string][]string, len(display))
	ids := make([]string, 0, len(display))
	for _, d := range display {
		groups[d.DisplayID] = []string{d.DisplayID}
		ids = append(ids, d.DisplayID)
	}
	if episodes == nil || len(ids) == 0 {
		return groups, nil
	}
	rows, err := episodes.pool.Query(ctx, `
		SELECT series_id, content_id FROM episodes WHERE series_id = ANY($1)
		UNION ALL
		SELECT work_content_id, edition_content_id FROM book_editions WHERE work_content_id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var displayID, itemID string
		if err := rows.Scan(&displayID, &itemID); err != nil {
			return nil, err
		}
		groups[displayID] = append(groups[displayID], itemID)
	}
	return groups, rows.Err()
}
