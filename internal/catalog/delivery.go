package catalog

import (
	"context"
	"fmt"
	"strings"
)

// DeliveryRequirements constrain the same file. A playback ceiling would
// accept lower resolutions and unknown metadata, neither of which proves
// that the requested version was delivered.
type DeliveryRequirements struct {
	Standard      bool // Explicit standard version. An unknown resolution or a UHD file proves nothing.
	Height        int32
	AudioLanguage string
}

func (d DeliveryRequirements) conditions(bind func(any) int) []string {
	var conditions []string
	if d.Height != 0 {
		conditions = append(conditions, fmt.Sprintf("lower(btrim(mf.resolution, %s)) = $%d", SQLTrimSpaceChars, bind(fmt.Sprintf("%dp", d.Height))))
	}
	if d.Standard {
		conditions = append(conditions, fmt.Sprintf("lower(btrim(mf.resolution, %s)) ~ '^(240|360|480|540|576|720|1080|1440)p$'", SQLTrimSpaceChars))
	}
	if d.AudioLanguage != "" {
		conditions = append(conditions, fmt.Sprintf("mf.audio_language_codes && $%d::text[]", bind(languageFilterCodes([]string{d.AudioLanguage}))))
	}
	return conditions
}

// DeliveredMovies returns only titles with a present movie file in an enabled
// library. A metadata row or an extra alone does not count.
func (r *ItemRepository) DeliveredMovies(ctx context.Context, ids []string, d DeliveryRequirements) (map[string]bool, error) {
	out := map[string]bool{}
	if len(ids) == 0 {
		return out, nil
	}
	args := []any{ids}
	where := []string{"mf.content_id = ANY($1)", playableFileExists, "mf.extra_id IS NULL", "mf.episode_id IS NULL", "f.enabled"}
	where = append(where, d.conditions(func(value any) int { args = append(args, value); return len(args) })...)
	rows, err := r.pool.Query(ctx, `SELECT DISTINCT mf.content_id FROM media_files mf
 JOIN media_folders f ON f.id=mf.media_folder_id
 JOIN media_item_libraries l ON l.content_id=mf.content_id AND l.media_folder_id=mf.media_folder_id
 WHERE `+strings.Join(where, " AND "), args...)
	if err != nil {
		return nil, fmt.Errorf("query delivered movies: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}
