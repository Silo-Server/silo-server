package bookworks

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/recommendations/embeddings"
)

// embeddingsPerCopy bounds one transaction that copies embeddings. Adding one to
// the vector index takes about 10 ms.
const embeddingsPerCopy = 20

// copyEmbeddings gives each of the works that has no embedding the one of the
// edition it shows, so that no provider is asked and paid for it again. It
// copies only a vector made from the text the edition has now, and only while
// the work says the same as that edition. The others wait for the embeddings
// job, as every new item does.
func (s *Service) copyEmbeddings(ctx context.Context, works []string) error {
	owed, _, err := s.owedEmbeddings(ctx, `bw.work_content_id = ANY($1)`, works, len(works))
	if err != nil {
		return err
	}
	copies, err := s.copyable(ctx, owed)
	if err != nil {
		return err
	}
	return s.storeEmbeddingCopies(ctx, copies)
}

// copyMissedEmbeddings does what copyEmbeddings does for every work: a server
// may have stopped between linking an edition and copying its embedding.
func (s *Service) copyMissedEmbeddings(ctx context.Context) error {
	return s.missedEmbeddings(ctx, func(copies []embeddingCopy) (bool, error) {
		return true, s.storeEmbeddingCopies(ctx, copies)
	})
}

// missedEmbeddings calls visit with the copies that are missing, a batch at a
// time, until it returns false.
func (s *Service) missedEmbeddings(ctx context.Context, visit func([]embeddingCopy) (bool, error)) error {
	for after := ""; ; {
		owed, last, err := s.owedEmbeddings(ctx, `bw.work_content_id > $1`, after, s.batch)
		if err != nil {
			return err
		}
		copies, err := s.copyable(ctx, owed)
		if err != nil {
			return err
		}
		if len(copies) > 0 {
			if more, err := visit(copies); err != nil || !more {
				return err
			}
		}
		if len(owed) < s.batch {
			return nil
		}
		after = last
	}
}

// owedEmbeddings returns works without an embedding whose source edition has
// one, by work, each with that edition's ID and the text its embedding is of.
func (s *Service) owedEmbeddings(ctx context.Context, where string, arg any, limit int) (owed map[string]embeddedEdition, last string, err error) {
	//nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
	rows, err := s.pool.Query(ctx, `
		SELECT bw.work_content_id, bw.source_edition_id, e.canonical_text
		FROM book_works bw
		JOIN media_item_embeddings e ON e.media_item_id = bw.source_edition_id
		WHERE `+where+`
		  AND NOT EXISTS (SELECT 1 FROM media_item_embeddings own WHERE own.media_item_id = bw.work_content_id)
		ORDER BY bw.work_content_id
		LIMIT $2`, arg, limit)
	if err != nil {
		return nil, "", fmt.Errorf("listing books without an embedding: %w", err)
	}
	owed = make(map[string]embeddedEdition)
	var edition embeddedEdition
	if _, err := pgx.ForEachRow(rows, []any{&last, &edition.id, &edition.text}, func() error {
		owed[last] = edition
		return nil
	}); err != nil {
		return nil, "", fmt.Errorf("listing books without an embedding: %w", err)
	}
	return owed, last, nil
}

type embeddedEdition struct{ id, text string }

// embeddingCopy is one vector to copy, with the text that it is of and the
// text to store for the work.
type embeddingCopy struct{ work, edition, editionText, workText string }

// copyable returns the copies for those of the owed works that say the same as
// their edition.
func (s *Service) copyable(ctx context.Context, owed map[string]embeddedEdition) ([]embeddingCopy, error) {
	if len(owed) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, 2*len(owed))
	for work, edition := range owed {
		ids = append(ids, work, edition.id)
	}
	items, err := s.items.GetByIDs(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("reading books to copy embeddings: %w", err)
	}
	people, err := catalog.NewPersonRepository(s.pool).ListForItems(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("reading the credits of books to copy embeddings: %w", err)
	}
	byID := make(map[string]*models.MediaItem, len(items))
	for _, item := range items {
		item.People = people[item.ContentID]
		byID[item.ContentID] = item
	}
	var copies []embeddingCopy
	for id, from := range owed {
		work, edition := byID[id], byID[from.id]
		if work == nil || edition == nil || embeddings.BuildEmbeddingText(edition) != from.text || sharedText(work) != sharedText(edition) {
			continue
		}
		copies = append(copies, embeddingCopy{work: id, edition: from.id, editionText: from.text, workText: embeddings.BuildEmbeddingText(work)})
	}
	return copies, nil
}

func (s *Service) storeEmbeddingCopies(ctx context.Context, copies []embeddingCopy) error {
	for some := range slices.Chunk(copies, embeddingsPerCopy) {
		if err := s.storeSomeEmbeddings(ctx, some); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) storeSomeEmbeddings(ctx context.Context, copies []embeddingCopy) error {
	works, editions := make([]string, len(copies)), make([]string, len(copies))
	editionTexts, workTexts := make([]string, len(copies)), make([]string, len(copies))
	for i, c := range copies {
		works[i], editions[i], editionTexts[i], workTexts[i] = c.work, c.edition, c.editionText, c.workText
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// The work's own text is stored with the vector: the embeddings job
		// compares it to see whether the book has changed since.
		if _, err := tx.Exec(ctx, `
			INSERT INTO media_item_embeddings (media_item_id, embedding, model, canonical_text)
			SELECT w.content_id, e.embedding, e.model, k.work_text
			FROM unnest($1::text[], $2::text[], $3::text[], $4::text[]) AS k(work, edition, edition_text, work_text)
			JOIN media_items w ON w.content_id = k.work
			JOIN media_item_embeddings e ON e.media_item_id = k.edition AND e.canonical_text = k.edition_text
			ON CONFLICT (media_item_id) DO NOTHING`, works, editions, editionTexts, workTexts); err != nil {
			return fmt.Errorf("copying embeddings to books: %w", err)
		}
		if err := catalog.EnqueueSearchIndexUpserts(ctx, tx, works); err != nil {
			return fmt.Errorf("queueing the search update of books with embeddings: %w", err)
		}
		return nil
	})
}

// sharedText is the part of an item's embedding text that a work takes from its
// source edition: title, year, genres, description and authors. The rest is the
// edition's own, such as its narrator, rating and language. It hardly moves the
// vector.
func sharedText(item *models.MediaItem) string {
	shared := models.MediaItem{Type: "book", Title: item.Title, Year: item.Year, Genres: item.Genres, Overview: item.Overview, Tagline: item.Tagline}
	for _, person := range item.People {
		if person.Kind == models.PersonKindAuthor {
			shared.People = append(shared.People, person)
		}
	}
	return embeddings.BuildEmbeddingText(&shared)
}
