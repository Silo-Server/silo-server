package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"

	"github.com/Silo-Server/silo-server/internal/models"
)

// AudiobookChapterSourceAdmin is the source of a chapter an admin wrote.
const AudiobookChapterSourceAdmin = "admin"

// AudiobookChapterOverrides returns, read through a pool or a transaction,
// the admin chapter list of each of the books that has one, keyed by content ID, on the whole book's timeline. A
// book without an override is absent; one whose override is empty maps to an
// empty, non-nil list, a book an admin left without chapters.
func AudiobookChapterOverrides(ctx context.Context, q rowQuerier, contentIDs []string) (map[string][]models.MediaChapter, error) {
	out := map[string][]models.MediaChapter{}
	if len(contentIDs) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT content_id, chapters FROM audiobook_chapter_overrides WHERE content_id = ANY($1)`, contentIDs)
	if err != nil {
		return nil, fmt.Errorf("catalog: load audiobook chapter overrides: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, fmt.Errorf("catalog: scan audiobook chapter override: %w", err)
		}
		chapters := []models.MediaChapter{}
		if err := json.Unmarshal(raw, &chapters); err != nil {
			return nil, fmt.Errorf("catalog: decode audiobook chapter override for %s: %w", id, err)
		}
		out[id] = chapters
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("catalog: read audiobook chapter overrides: %w", err)
	}
	return out, nil
}

// SetAudiobookChapterOverride stores an admin's chapter list for a book,
// replacing any earlier one. No scan writes it, so it outlasts rescans.
func SetAudiobookChapterOverride(ctx context.Context, db itemExecer, contentID string, chapters []models.MediaChapter) error {
	if chapters == nil {
		chapters = []models.MediaChapter{}
	}
	raw, err := json.Marshal(chapters)
	if err != nil {
		return fmt.Errorf("catalog: encode audiobook chapters: %w", err)
	}
	if _, err := db.Exec(ctx, `
		INSERT INTO audiobook_chapter_overrides (content_id, chapters, updated_at)
		VALUES ($1, $2, NOW())
		ON CONFLICT (content_id) DO UPDATE SET chapters = EXCLUDED.chapters, updated_at = NOW()
	`, contentID, raw); err != nil {
		return fmt.Errorf("catalog: store audiobook chapters: %w", err)
	}
	return nil
}

// ClearAudiobookChapterOverride drops a book's admin chapter list, so its
// chapters come from its files again.
func ClearAudiobookChapterOverride(ctx context.Context, db itemExecer, contentID string) error {
	if _, err := db.Exec(ctx, `DELETE FROM audiobook_chapter_overrides WHERE content_id = $1`, contentID); err != nil {
		return fmt.Errorf("catalog: clear audiobook chapters: %w", err)
	}
	return nil
}

// SplitAudiobookChapters lays a book-wide chapter list over the book's parts,
// in play order, for views that show chapters per file: each chapter goes to
// the part it starts in, with times relative to that part, ending no later
// than the part does. The parts are copied, not changed. A part's length is
// its precise duration when probed, else its whole-second duration.
func SplitAudiobookChapters(files []*models.MediaFile, chapters []models.MediaChapter) []*models.MediaFile {
	ordered := slices.Clone(chapters)
	slices.SortStableFunc(ordered, func(a, b models.MediaChapter) int {
		if a.StartSeconds < b.StartSeconds {
			return -1
		}
		if a.StartSeconds > b.StartSeconds {
			return 1
		}
		return 0
	})
	out := make([]*models.MediaFile, 0, len(files))
	offset := 0.0
	next := 0
	for i, f := range files {
		if f == nil {
			continue
		}
		length := f.PreciseDuration
		if length <= 0 {
			length = float64(f.Duration)
		}
		end := offset + length
		last := i == len(files)-1
		part := *f
		part.Chapters = []models.MediaChapter{}
		for next < len(ordered) && (last || ordered[next].StartSeconds < end) {
			c := ordered[next]
			stop := c.EndSeconds
			if !last && stop > end {
				stop = end
			}
			part.Chapters = append(part.Chapters, models.MediaChapter{
				Index:        len(part.Chapters),
				Title:        c.Title,
				StartSeconds: max(c.StartSeconds-offset, 0),
				EndSeconds:   max(stop-offset, 0),
				Source:       AudiobookChapterSourceAdmin,
			})
			next++
		}
		out = append(out, &part)
		offset = end
	}
	return out
}

// applyAudiobookChapterOverride replaces an audiobook's per-file chapters
// with its admin chapter list, when it has one. A failed read keeps the
// files' own chapters.
func (s *DetailService) applyAudiobookChapterOverride(ctx context.Context, contentID string, files []*models.MediaFile) []*models.MediaFile {
	if s == nil || s.itemRepo == nil || s.itemRepo.pool == nil || len(files) == 0 {
		return files
	}
	overrides, err := AudiobookChapterOverrides(ctx, s.itemRepo.pool, []string{contentID})
	if err != nil {
		slog.WarnContext(ctx, "catalog: audiobook chapter override unavailable", "component", "catalog", "content_id", contentID, "error", err)
		return files
	}
	chapters, ok := overrides[contentID]
	if !ok {
		return files
	}
	return SplitAudiobookChapters(files, chapters)
}
