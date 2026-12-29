package scanner

import (
	"context"
	"fmt"
)

// mangaChapterWrite turns a parsed (volume, index, has) into the (index, volume)
// values to persist: index is nil when has=false, volume is "" when absent.
func mangaChapterWrite(volume string, index float64, has bool) (idx *float64, vol string) {
	if !has {
		return nil, ""
	}
	i := index
	return &i, volume
}

// upsertMangaChapter inserts or updates a row in manga_chapters for the given
// chapter. A nil index is stored as NULL (chapter number unparseable or absent).
func upsertMangaChapter(ctx context.Context, exec ebookSQLExecutor, chapterID, seriesID string, index *float64, volume string) error {
	_, err := exec.Exec(ctx, `
		INSERT INTO manga_chapters (chapter_content_id, series_content_id, chapter_index, volume, updated_at)
		VALUES ($1, $2, $3, $4, NOW())
		ON CONFLICT (chapter_content_id) DO UPDATE SET
			series_content_id = EXCLUDED.series_content_id,
			chapter_index     = EXCLUDED.chapter_index,
			volume            = EXCLUDED.volume,
			updated_at        = NOW()
	`, chapterID, seriesID, index, volume)
	if err != nil {
		return fmt.Errorf("upsert manga_chapters row: %w", err)
	}
	return nil
}
