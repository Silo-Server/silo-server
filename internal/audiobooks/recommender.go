package audiobooks

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/librarykind"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/recommendations"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// ABSRecommender implements abs.Recommender by reusing the catalog
// recommendations pipeline. Embedding-based nearest-neighbor search is
// preferred: an audiobook has the embedding of its book, whose nearest books
// answer with their audiobooks. When the book has no embedding yet, we fall
// back to a shared-genre audiobook lookup so the /items/{id}/similar surface
// always returns something useful.
type ABSRecommender struct {
	Pool *pgxpool.Pool
	Recs *recommendations.Repo
}

var _ abs.Recommender = (*ABSRecommender)(nil)

// Similar returns up to limit audiobook content_ids related to contentID.
// Excludes books by the same author so callers can pair this with a
// dedicated "Also by author" rail without overlap. Returns empty on any
// upstream error rather than failing the whole detail page.
//
// The list is ranked only by what access lets the viewer read. The caller leaves out
// the recordings that they may not see.
func (r *ABSRecommender) Similar(ctx context.Context, contentID string, limit int, access catalog.AccessFilter) ([]string, error) {
	if limit <= 0 {
		limit = 10
	}
	if r.Pool == nil {
		return nil, nil
	}
	if r.Recs != nil {
		if ids, err := r.nearestAudiobooks(ctx, contentID, limit, access); err == nil && len(ids) > 0 {
			return ids, nil
		}
	}
	// Fallback: shared-genre + same-language + different-author lookup.
	const q = `
		WITH this_genres AS (
			SELECT unnest(genres) AS g FROM media_items WHERE content_id = $1
		),
		this_author AS (
			SELECT person_id FROM item_people WHERE content_id = $1 AND kind = $2
		)
		SELECT m.content_id
		FROM media_items m
		WHERE m.type = 'audiobook'
		  AND m.content_id <> $1
		  AND m.genres && (SELECT array_agg(g) FROM this_genres)
		  AND NOT EXISTS (
			SELECT 1 FROM item_people ip
			WHERE ip.content_id = m.content_id
			  AND ip.kind = $2
			  AND ip.person_id IN (SELECT person_id FROM this_author)
		  )
		ORDER BY
			cardinality(ARRAY(SELECT unnest(m.genres) INTERSECT SELECT g FROM this_genres)) DESC,
			COALESCE(m.year, 0) DESC,
			LOWER(m.sort_title)
		LIMIT $3
	`
	rows, err := r.Pool.Query(ctx, q, contentID, models.PersonKindAuthor, limit)
	if err != nil {
		return nil, fmt.Errorf("abs recommender: fallback query: %w", err)
	}
	defer rows.Close()
	ids := make([]string, 0, limit)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("abs recommender: scan: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// nearestAudiobooks returns up to limit audiobooks of the books nearest to the
// one contentID belongs to, nearest first. Each recording of a book is an item of
// its own to Audiobookshelf, so all of them are listed. It returns none when the
// book has no embedding, or one made of an edition that the viewer may not see.
func (r *ABSRecommender) nearestAudiobooks(ctx context.Context, contentID string, limit int, access catalog.AccessFilter) ([]string, error) {
	books, err := catalog.BooksOfEditions(ctx, r.Pool, []string{contentID})
	if err != nil {
		return nil, err
	}
	bookID := userstore.BookState(books).Of(contentID)
	embedding, _, err := r.Recs.GetSimilarSource(ctx, bookID, access)
	if err != nil || embedding == nil {
		return nil, err
	}
	nearest, err := r.Recs.FindSimilar(ctx, embedding, []string{bookID}, []string{"book", librarykind.FormatAudiobook}, limit*3, access)
	if err != nil {
		return nil, err
	}
	bookIDs := make([]string, len(nearest))
	for i, item := range nearest {
		bookIDs[i] = item.MediaItemID
	}
	editions, err := catalog.EditionsOfBooks(ctx, r.Pool, bookIDs)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, limit)
	for _, id := range bookIDs {
		if len(editions[id]) == 0 { // an audiobook without a book
			ids = append(ids, id)
		}
		for _, edition := range editions[id] {
			if edition.Type == librarykind.FormatAudiobook {
				ids = append(ids, edition.ContentID)
			}
		}
	}
	return ids[:min(limit, len(ids))], nil
}
