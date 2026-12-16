package catalog

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/models"
)

// itemArtworkColumnNames is the 12-column subset of media_items read when
// resolving item, season, episode, or extra artwork (slot paths, localization
// default language, lock flags, local-sidecar poster origin, and type/ID for
// access gating). It omits overview, tagline, genres, studios, networks,
// countries, keywords, thumbhashes, ratings, and timestamps.
var itemArtworkColumnNames = []string{
	cursorContentIDColumn, displayFilterFieldType, "default_metadata_language",
	artworkPosterPathColumn, artworkPosterSourceColumn, artworkBackdropPathColumn, artworkLogoPathColumn,
	bannerPathColumn, thumbPathColumn, clearArtPathColumn, discPathColumn,
	"locked_fields",
}

var itemArtworkColumns = func() string {
	exprs := make([]string, len(itemArtworkColumnNames))
	for i, col := range itemArtworkColumnNames {
		exprs[i] = itemColumnExpr("", col)
	}
	return strings.Join(exprs, ", ")
}()

const (
	itemArtworkByIDSQL    = `SELECT `
	episodeArtworkColumns = `content_id, series_id, COALESCE(still_path, '')`
	seasonArtworkColumns  = `content_id, series_id, default_metadata_language, COALESCE(poster_path, ''), COALESCE(backdrop_path, ''), locked_fields`
	extraArtworkColumns   = `content_id, parent_id, still_path`
)

func scanItemArtwork(row pgx.Row) (*models.MediaItem, error) {
	var item models.MediaItem
	err := row.Scan(
		&item.ContentID,
		&item.Type,
		&item.DefaultMetadataLanguage,
		&item.PosterPath,
		&item.PosterSourcePath,
		&item.BackdropPath,
		&item.LogoPath,
		&item.BannerPath,
		&item.ThumbPath,
		&item.ClearArtPath,
		&item.DiscPath,
		&item.LockedFields,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrItemNotFound
		}
		return nil, fmt.Errorf("scanning media item artwork: %w", err)
	}
	return &item, nil
}

// GetArtworkByID retrieves the lightweight artwork-lookup projection of a
// media item (12 columns vs 65 in GetByID), returning ErrItemNotFound when
// absent.
func (r *ItemRepository) GetArtworkByID(ctx context.Context, contentID string) (*models.MediaItem, error) {
	query := itemArtworkByIDSQL + itemArtworkColumns + ` FROM media_items WHERE content_id = $1`
	return scanItemArtwork(r.pool.QueryRow(ctx, query, contentID))
}

func scanEpisodeArtwork(row pgx.Row) (*models.Episode, error) {
	var ep models.Episode
	err := row.Scan(&ep.ContentID, &ep.SeriesID, &ep.StillPath)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrEpisodeNotFound
		}
		return nil, fmt.Errorf("scanning episode artwork: %w", err)
	}
	return &ep, nil
}

// GetArtworkByID retrieves the lightweight artwork-lookup projection of an
// episode (3 columns vs 30 in GetByID), returning ErrEpisodeNotFound when
// absent.
func (r *EpisodeRepository) GetArtworkByID(ctx context.Context, contentID string) (*models.Episode, error) {
	query := `SELECT ` + episodeArtworkColumns + ` FROM episodes WHERE content_id = $1`
	return scanEpisodeArtwork(r.pool.QueryRow(ctx, query, contentID))
}

func scanSeasonArtwork(row pgx.Row) (*models.Season, error) {
	var s models.Season
	err := row.Scan(
		&s.ContentID,
		&s.SeriesID,
		&s.DefaultMetadataLanguage,
		&s.PosterPath,
		&s.BackdropPath,
		&s.LockedFields,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrSeasonNotFound
		}
		return nil, fmt.Errorf("scanning season artwork: %w", err)
	}
	return &s, nil
}

// GetArtworkByID retrieves the lightweight artwork-lookup projection of a
// season (6 columns vs 24 in GetByID), returning ErrSeasonNotFound when absent.
func (r *SeasonRepository) GetArtworkByID(ctx context.Context, contentID string) (*models.Season, error) {
	query := `SELECT ` + seasonArtworkColumns + ` FROM seasons WHERE content_id = $1`
	return scanSeasonArtwork(r.pool.QueryRow(ctx, query, contentID))
}

func scanExtraArtwork(row pgx.Row) (*models.MediaExtra, error) {
	var extra models.MediaExtra
	err := row.Scan(&extra.ContentID, &extra.ParentID, &extra.StillPath)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrExtraNotFound
		}
		return nil, fmt.Errorf("scanning media extra artwork: %w", err)
	}
	return &extra, nil
}

// GetArtworkByID retrieves the lightweight artwork-lookup projection of a
// local extra (3 columns vs 8 in GetByID), returning ErrExtraNotFound when
// absent.
func (r *ExtraRepository) GetArtworkByID(ctx context.Context, contentID string) (*models.MediaExtra, error) {
	query := `SELECT ` + extraArtworkColumns + ` FROM media_extras WHERE content_id = $1`
	return scanExtraArtwork(r.pool.QueryRow(ctx, query, contentID))
}
