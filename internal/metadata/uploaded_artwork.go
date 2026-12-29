package metadata

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/imageutil"
)

// uploadedImageSourcePrefix marks artwork an admin uploaded. Its bytes exist
// only in artwork storage, so it is one of the non-provider schemes image
// caching, reconcile and the ladder backfill never try to download.
const uploadedImageSourcePrefix = "upload://"

// MaxUploadedImageBytes caps an uploaded poster, backdrop or logo, like
// collection artwork.
const MaxUploadedImageBytes = 10 << 20

// ErrUnsupportedUploadedImage rejects an upload that is not a JPEG, PNG or
// WebP image, or whose pixel data does not decode.
var ErrUnsupportedUploadedImage = errors.New("uploaded file is not a JPEG, PNG or WebP image")

// ErrImageUploadUnavailable reports a server whose image caching cannot store
// uploaded bytes.
var ErrImageUploadUnavailable = errors.New("image caching does not support uploaded artwork")

// uploadableImageTypes are the formats an upload may be, by its bytes rather
// than the type the client declared.
var uploadableImageTypes = map[string]bool{"image/jpeg": true, "image/png": true, "image/webp": true}

// IsUploadedImageSource reports whether an image source names artwork an
// admin uploaded (upload://).
func IsUploadedImageSource(source string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(source)), uploadedImageSourcePrefix)
}

// UploadedArtworkKeyQuery selects the storage keys of one kind of uploaded
// artwork, one key per row.
type UploadedArtworkKeyQuery struct {
	Table  string // the only table SQL reads
	Source string // what the keys are, for messages
	SQL    string
}

// UploadedArtworkKeyQueries cover every key that holds artwork uploaded for an
// item, season, episode or person. Those bytes exist only in artwork storage,
// so backups and storage transitions copy these keys and the sizes beside
// them. Collection images and library posters have their own prefixes and are
// not included.
func UploadedArtworkKeyQueries() []UploadedArtworkKeyQuery {
	storedKeys := func(table, column, source string) UploadedArtworkKeyQuery {
		return UploadedArtworkKeyQuery{Table: table, Source: source,
			SQL: fmt.Sprintf(`SELECT DISTINCT %[1]s FROM public.%[2]s WHERE coalesce(%[1]s, '') NOT IN ('', '-') AND %[1]s NOT LIKE '%%://%%'`, column, table)}
	}
	var queries []UploadedArtworkKeyQuery
	for _, col := range UploadedArtworkColumns() {
		query := storedKeys(col.Table, col.PathColumn, "uploaded artwork")
		query.SQL += fmt.Sprintf(` AND lower(coalesce(%s, '')) LIKE '%s'`, col.SourceColumn, IsUploadedSourceSQL)
		queries = append(queries, query)
	}
	// Posters uploaded for arranged seasons (episode ordering), held even
	// while no season row shows them.
	return append(queries,
		storedKeys("series_custom_seasons", "poster_path", "arranged season poster"),
		storedKeys("series_custom_season_uploads", "path", "arranged season poster upload"),
	)
}

// UnsavedLocalArtwork returns the original keys under local/ that were recorded
// for storing in the last hour and that no row names. The image cache records an
// image before it writes the first file, and an upload saves its row after the
// last, so these include the uploads in between. Only an upload with the same
// bytes as the sidecar copy its row still names is missing, because both have
// one key. The rest are sidecar copies in the same state and images a row
// stopped naming in that hour.
func UnsavedLocalArtwork(ctx context.Context, pool *pgxpool.Pool) ([]string, error) {
	rows, err := pool.Query(ctx, `SELECT original_path FROM artwork_revision_gc_candidates
		WHERE original_path LIKE 'local/%' AND updated_at > now() - interval '1 hour'`)
	if err != nil {
		return nil, fmt.Errorf("list recent local artwork: %w", err)
	}
	keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("list recent local artwork: %w", err)
	}
	// In batches: after a large scan or an earlier move the hour can hold
	// hundreds of thousands of keys. PostgreSQL refuses that many in one query,
	// and larger batches than this take longer to plan.
	var unsaved []string
	for batch := range slices.Chunk(keys, 1000) {
		referenced, err := referencedArtworkPaths(ctx, pool, batch)
		if err != nil {
			return nil, err
		}
		for _, key := range batch {
			if _, saved := referenced[key]; !saved {
				unsaved = append(unsaved, key)
			}
		}
	}
	return unsaved, nil
}

// ApplyUploadedItemImageRequest describes an image an admin uploaded for a
// movie or series, or a season's poster.
type ApplyUploadedItemImageRequest struct {
	ContentID    string // the movie or series; a season's series
	ContentType  string // "movie" or "series"
	ImageType    ImageType
	SeasonNumber *int // set for a season's or an episode's image
	// EpisodeNumber is set for an episode still, with SeasonNumber.
	EpisodeNumber *int
	Data          []byte
}

// ApplyUploadedItemImageResult is the cached upload and the source to publish
// with it.
type ApplyUploadedItemImageResult struct {
	ApplyItemImageResult
	SourcePath string // upload:// and the image's SHA-256
}

// ApplyUploadedItemImage caches an uploaded image under the item's local/
// keys, beside its local sidecar artwork, so the picker lists it as a local
// choice. The source records only the image's digest: nothing can download it
// again.
func (s *MetadataService) ApplyUploadedItemImage(ctx context.Context, req ApplyUploadedItemImageRequest) (*ApplyUploadedItemImageResult, error) {
	byteCacher, ok := s.imageCacher.(ImageByteCacher)
	if !ok {
		return nil, ErrImageUploadUnavailable
	}
	if len(req.Data) == 0 || !uploadableImageTypes[http.DetectContentType(req.Data)] {
		return nil, ErrUnsupportedUploadedImage
	}
	digest := sha256.Sum256(req.Data)
	source := uploadedImageSourcePrefix + "sha256:" + hex.EncodeToString(digest[:])
	result, err := byteCacher.CacheImageBytes(ctx, req.Data, CacheImageRequest{
		SourceURL:        source,
		ProviderID:       imageCacheLocalProviderID,
		ContentType:      imageCacheContentType(req.ContentType),
		ContentID:        req.ContentID,
		ImageType:        req.ImageType,
		SeasonNumber:     req.SeasonNumber,
		EpisodeNumber:    req.EpisodeNumber,
		KeyDiscriminator: hex.EncodeToString(digest[:4]),
	})
	if err != nil {
		if imageutil.SourceUnusable(err, req.Data) {
			return nil, fmt.Errorf("%w: %w", ErrUnsupportedUploadedImage, err)
		}
		return nil, fmt.Errorf("caching image: %w", err)
	}
	if result == nil {
		return nil, errors.New("image cache returned no result")
	}
	storedPath := CachedImageOriginalPath(result)
	if storedPath == "" {
		return nil, errors.New("image cache returned empty stored path")
	}
	return &ApplyUploadedItemImageResult{
		ApplyItemImageResult: ApplyItemImageResult{
			StoredPath: storedPath,
			Revision:   result.Revision,
			Thumbhash:  result.Thumbhash,
		},
		SourcePath: source,
	}, nil
}
