package catalog

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// DeliveryRequirements constrain the same file. A playback ceiling would
// accept lower resolutions and unknown metadata, neither of which proves
// that the requested version was delivered.
type DeliveryRequirements struct {
	Standard      bool // Explicit standard version. An unknown resolution or a UHD file proves nothing.
	Height        int32
	MaxHeight     int32
	AudioLanguage string
}

// DeliverySnapshot reads the files for multiple requirements from the same
// catalog version. It is valid only during ReadDeliveries.
type DeliverySnapshot struct{ db rowQuerier }

// ReadDeliveries keeps a scan from replacing one file between two checks
// and making both versions appear present at once.
func (r *ItemRepository) ReadDeliveries(ctx context.Context, read func(DeliverySnapshot) error) error {
	return pgx.BeginTxFunc(ctx, r.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		return read(DeliverySnapshot{db: tx})
	})
}

func (d DeliveryRequirements) conditions(bind func(any) int) []string {
	var conditions []string
	if d.Height != 0 {
		conditions = append(conditions, fmt.Sprintf("lower(btrim(mf.resolution, %s)) = $%d", SQLTrimSpaceChars, bind(fmt.Sprintf("%dp", d.Height))))
	}
	if d.MaxHeight != 0 {
		// A ceiling needs a known, positive resolution class. A bounded
		// capture returns NULL for unknown or malformed catalog labels.
		conditions = append(conditions, fmt.Sprintf("substring(lower(btrim(mf.resolution, %s)) from '^([1-9][0-9]{0,4})p$')::int <= $%d", SQLTrimSpaceChars, bind(d.MaxHeight)))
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
	return DeliverySnapshot{db: r.pool}.DeliveredMovies(ctx, ids, d)
}

func (s DeliverySnapshot) DeliveredMovies(ctx context.Context, ids []string, d DeliveryRequirements) (map[string]bool, error) {
	out := map[string]bool{}
	if len(ids) == 0 {
		return out, nil
	}
	args := []any{ids}
	where := []string{"mf.content_id = ANY($1)", playableFileExists, "mf.extra_id IS NULL", "mf.episode_id IS NULL", "f.enabled"}
	where = append(where, d.conditions(func(value any) int { args = append(args, value); return len(args) })...)
	rows, err := s.db.Query(ctx, `SELECT DISTINCT mf.content_id FROM media_files mf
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
