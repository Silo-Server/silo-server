package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/contentid"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/netguard"
)

// ImageService defines the image-related methods on MetadataService
// needed by the admin image handler.
type ImageService interface {
	// ImageProviderIDs returns nil only when the lookup failed.
	ImageProviderIDs(ctx context.Context, item *models.MediaItem, season *models.Season, episode *models.Episode) map[string]string
	FetchItemImages(ctx context.Context, providerIDs map[string]string, contentType string, language string, folderID int) ([]metadata.RemoteImage, map[string]string, error)
	FetchSeasonImages(ctx context.Context, providerIDs map[string]string, language string, folderID int, seasonNumber int) ([]metadata.RemoteImage, map[string]string, error)
	FetchEpisodeImages(ctx context.Context, providerIDs map[string]string, language string, folderID int, seasonNumber, episodeNumber int, episodeIDs map[string]string) ([]metadata.RemoteImage, map[string]string, error)
	ApplyItemImage(ctx context.Context, req metadata.ApplyItemImageRequest) (*metadata.ApplyItemImageResult, error)
	FetchItemImagesWithLocal(ctx context.Context, providerIDs map[string]string, contentType string, language string, folderID int, contentID string) ([]metadata.RemoteImage, map[string]string, error)
	LocalImagePreview(ctx context.Context, contentID string, sourceURL string) (string, error)
	ApplyLocalItemImage(ctx context.Context, req metadata.ApplyLocalItemImageRequest) (*metadata.ApplyItemImageResult, error)
	ApplyUploadedItemImage(ctx context.Context, req metadata.ApplyUploadedItemImageRequest) (*metadata.ApplyUploadedItemImageResult, error)
}

// ImageItemLookup loads media items, seasons, and episodes by content ID.
type ImageItemLookup interface {
	GetByID(ctx context.Context, contentID string) (*models.MediaItem, error)
}

// ImageSeasonLookup loads seasons by content ID.
type ImageSeasonLookup interface {
	GetByID(ctx context.Context, contentID string) (*models.Season, error)
}

// ImageEpisodeLookup loads episodes by content ID.
type ImageEpisodeLookup interface {
	GetByID(ctx context.Context, contentID string) (*models.Episode, error)
}

// ImageURLResolver resolves image URLs for display (plugin-prefixed → HTTP).
type ImageURLResolver interface {
	ResolveImageURL(ctx context.Context, path string, variant string) string
	ResolveImageURLs(ctx context.Context, paths []string, variant string) map[string]string
}

// artworkPublisher publishes a chosen image and reclaims one that could not
// be published. *catalog.DetailService implements it.
type artworkPublisher interface {
	PublishArtworkSelection(ctx context.Context, selection catalog.ArtworkSelection) error
	QueueArtworkRevisionGC(ctx context.Context, originalPath, imageType string, notBefore time.Time) error
}

// AdminImageHandler handles endpoints for browsing and selecting item images.
type AdminImageHandler struct {
	items         ImageItemLookup
	seasons       ImageSeasonLookup
	episodes      ImageEpisodeLookup
	folders       MatchFolderLookup
	imageSvc      ImageService
	imageResolver ImageURLResolver
	detailSvc     artworkPublisher
	EventsHub     *evt.Hub
	EventBus      cache.EventBus
}

// NewAdminImageHandler creates a handler for admin image selection endpoints.
func NewAdminImageHandler(
	items ImageItemLookup,
	seasons ImageSeasonLookup,
	episodes ImageEpisodeLookup,
	folders MatchFolderLookup,
	imageSvc ImageService,
	imageResolver ImageURLResolver,
	detailSvc *catalog.DetailService,
) *AdminImageHandler {
	return &AdminImageHandler{
		items:         items,
		seasons:       seasons,
		episodes:      episodes,
		folders:       folders,
		imageSvc:      imageSvc,
		imageResolver: imageResolver,
		detailSvc:     detailSvc,
	}
}

// itemTypeSeries is the media item type for a series.
const itemTypeSeries = "series"

// offersLocalImages reports whether the picker offers local sidecar artwork
// for an item type: the NFO provider serves movies and series only.
func offersLocalImages(itemType string) bool {
	return itemType == itemTypeMovie || itemType == itemTypeSeries
}

// --- Request/Response types ---

type itemImageEntry struct {
	ProviderID  string  `json:"provider_id"`
	URL         string  `json:"url"`
	OriginalURL string  `json:"original_url"`
	Type        string  `json:"type"`
	Language    string  `json:"language"`
	Width       int     `json:"width"`
	Height      int     `json:"height"`
	Rating      float64 `json:"rating"`
	// Fallback marks show artwork a season list offers after the season's own
	// images. It is set only on season lists and is left out of JSON.
	Fallback bool `json:"-"`
}

type getItemImagesResponse struct {
	Images         []itemImageEntry  `json:"images"`
	Current        currentImages     `json:"current"`
	ProviderErrors map[string]string `json:"provider_errors,omitempty"`
}

type currentImages struct {
	PosterURL   string `json:"poster_url,omitempty"`
	BackdropURL string `json:"backdrop_url,omitempty"`
	LogoURL     string `json:"logo_url,omitempty"`
	StillURL    string `json:"still_url,omitempty"`
}

type applyItemImageRequest struct {
	OriginalURL string `json:"original_url"`
	Type        string `json:"type"`
	ProviderID  string `json:"provider_id"`
}

type applyItemImageResponse struct {
	ContentID  string `json:"content_id"`
	StoredPath string `json:"stored_path"`
	Thumbhash  string `json:"thumbhash"`
	ImageURL   string `json:"image_url,omitempty"`
	Revision   string `json:"revision,omitempty"`
}

// resolvedItem holds the result of looking up a content ID across all three tables.
type resolvedItem struct {
	contentType string // "movie", "series", "season", "episode"
	// The parent MediaItem (for movies/series it's the item itself;
	// for seasons/episodes it's the owning series).
	parentItem *models.MediaItem
	// The season/episode model, if applicable.
	season  *models.Season
	episode *models.Episode
}

// resolveContentID looks up a content ID in media_items, then seasons, then episodes.
// Returns the resolved item info including the parent MediaItem (for provider IDs).
func (h *AdminImageHandler) resolveContentID(ctx context.Context, contentID string) (*resolvedItem, error) {
	// Try media_items first.
	item, err := h.items.GetByID(ctx, contentID)
	if err == nil {
		return &resolvedItem{
			contentType: item.Type,
			parentItem:  item,
		}, nil
	}
	if !errors.Is(err, catalog.ErrItemNotFound) {
		return nil, err
	}

	// Try seasons.
	season, err := h.seasons.GetByID(ctx, contentID)
	if err == nil {
		// Load the parent series for provider IDs.
		parentItem, err := h.items.GetByID(ctx, season.SeriesID)
		if err != nil {
			return nil, err
		}
		return &resolvedItem{
			contentType: "season",
			parentItem:  parentItem,
			season:      season,
		}, nil
	}
	if !errors.Is(err, catalog.ErrSeasonNotFound) {
		return nil, err
	}

	// Try episodes.
	ep, err := h.episodes.GetByID(ctx, contentID)
	if err == nil {
		parentItem, err := h.items.GetByID(ctx, ep.SeriesID)
		if err != nil {
			return nil, err
		}
		return &resolvedItem{
			contentType: "episode",
			parentItem:  parentItem,
			episode:     ep,
		}, nil
	}
	if !errors.Is(err, catalog.ErrEpisodeNotFound) {
		return nil, err
	}

	return nil, catalog.ErrItemNotFound
}

type AdminItemImagesView = getItemImagesResponse

// GetAdminItemImages lists provider choices plus, for a movie or series, the
// local sidecar artwork next to its files.
func (h *AdminImageHandler) GetAdminItemImages(ctx context.Context, contentID string) (AdminItemImagesView, error) {
	return h.listItemImages(ctx, contentID, true)
}

// listItemImages fetches the image choices for a movie, series, season or
// episode, with display URLs resolved. A season list marks show artwork as a
// fallback. includeLocal adds sidecar artwork for a movie or series and the
// uploaded images the item shows.
func (h *AdminImageHandler) listItemImages(ctx context.Context, contentID string, includeLocal bool) (AdminItemImagesView, error) {
	resolved, err := h.resolveContentID(ctx, contentID)
	if err != nil {
		if errors.Is(err, catalog.ErrItemNotFound) {
			return AdminItemImagesView{}, apiError(http.StatusNotFound, "not_found", "Item not found")
		}
		slog.ErrorContext(ctx, "admin images: resolve content ID failed", "component", "api", "content_id", contentID, "error", err)
		return AdminItemImagesView{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to resolve item")
	}

	// Determine the folder ID for chain resolution.
	// For seasons/episodes, use the parent series content ID.
	lookupContentID := resolved.parentItem.ContentID
	folderID, err := h.resolveImageFolderID(ctx, lookupContentID)
	if err != nil {
		slog.ErrorContext(ctx, "admin images: resolve folder failed", "component", "api", "content_id", contentID, "error", err)
		return AdminItemImagesView{}, apiError(http.StatusInternalServerError, "internal_error", "Could not determine library for item")
	}

	// Build provider IDs map from the parent item.
	providerIDs := h.imageSvc.ImageProviderIDs(ctx, resolved.parentItem, resolved.season, resolved.episode)

	// Determine the language preference. Use the parent item's default
	// metadata language, or fall back to "en".
	language := resolved.parentItem.DefaultMetadataLanguage
	if language == "" {
		language = "en"
	}

	var images []metadata.RemoteImage
	var providerErrors map[string]string
	// Only the movie and series list runs sidecar discovery. Every other list
	// treats a file:// URL as an ordinary provider choice, as before.
	withLocal := includeLocal && resolved.season == nil && resolved.episode == nil && offersLocalImages(resolved.parentItem.Type)
	switch {
	case providerIDs == nil && !withLocal:
		// The child's IDs or numbers may belong to a previous show.
		// Skip the provider call and keep uploads available below.
	case resolved.season != nil:
		images, providerErrors, err = h.imageSvc.FetchSeasonImages(
			ctx, providerIDs, language, folderID, resolved.season.SeasonNumber,
		)
	case resolved.episode != nil:
		season, number := resolved.episode.ProviderNumbers()
		images, providerErrors, err = h.imageSvc.FetchEpisodeImages(
			ctx, providerIDs, language, folderID, season, number, episodeProviderIDs(resolved.episode),
		)
	case withLocal:
		images, providerErrors, err = h.imageSvc.FetchItemImagesWithLocal(
			ctx, providerIDs, resolved.parentItem.Type, language, folderID, resolved.parentItem.ContentID,
		)
	default:
		// Movies and series use their own type for the plugin image call.
		// Seasons and episodes are handled above so neither can fall back to
		// the parent series' artwork.
		images, providerErrors, err = h.imageSvc.FetchItemImages(
			ctx, providerIDs, resolved.parentItem.Type, language, folderID,
		)
	}
	if err != nil {
		slog.ErrorContext(ctx, "admin images: fetch failed", "component", "api", "content_id", contentID, "error", err)
		return AdminItemImagesView{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to fetch images")
	}
	if providerIDs == nil {
		if providerErrors == nil {
			providerErrors = map[string]string{}
		}
		providerErrors["chain"] = "Image provider lookup failed"
	}

	// An image an admin uploaded exists only in artwork storage, so the list
	// offers it with the local choices while the item shows it.
	var uploads []itemImageEntry
	if includeLocal {
		uploads = shownUploads(resolved)
	}

	// Batch-resolve plugin-prefixed URLs and uploads' stored paths for
	// display. Local files get an inline preview below instead.
	rawPaths := make([]string, 0, len(images)+len(uploads))
	for _, img := range images {
		if !withLocal || !metadata.IsLocalImageSource(img.URL) {
			rawPaths = append(rawPaths, img.URL)
		}
	}
	for _, upload := range uploads {
		rawPaths = append(rawPaths, upload.URL)
	}
	var resolvedURLs map[string]string
	if h.imageResolver != nil && len(rawPaths) > 0 {
		resolvedURLs = h.imageResolver.ResolveImageURLs(ctx, rawPaths, "card")
	}

	// Build the response entries.
	entries := make([]itemImageEntry, 0, len(images))
	for _, img := range images {
		displayURL := img.URL
		providerID := img.ProviderID
		if withLocal && metadata.IsLocalImageSource(img.URL) {
			// A file the picker cannot preview could not be applied either:
			// both read it under the same confinement and size checks. Report
			// the failure so the admin can tell why the choice is missing.
			preview, err := h.imageSvc.LocalImagePreview(ctx, resolved.parentItem.ContentID, img.URL)
			if err != nil {
				slog.WarnContext(ctx, "admin images: local image preview failed", "component", "api", "content_id", contentID, "error", logredact.SanitizeText(err.Error()))
				if providerErrors == nil {
					providerErrors = map[string]string{}
				}
				providerErrors[metadata.LocalImageProviderID] = "Local image preview failed"
				continue
			}
			displayURL = preview
			providerID = metadata.LocalImageProviderID
		} else if resolved, ok := resolvedURLs[img.URL]; ok && resolved != "" {
			displayURL = resolved
		}
		entries = append(entries, itemImageEntry{
			ProviderID:  providerID,
			URL:         displayURL,
			OriginalURL: img.URL,
			Type:        metadata.ImageTypeToString(img.Type),
			Language:    img.Language,
			Width:       img.Width,
			Height:      img.Height,
			Rating:      img.Rating,
			Fallback:    resolved.season != nil && img.SeasonNumber == nil,
		})
	}

	for _, upload := range uploads {
		if displayURL := resolvedURLs[upload.URL]; displayURL != "" {
			upload.URL = displayURL
		}
		entries = append(entries, upload)
	}

	// Include current image paths so the frontend can highlight them.
	current := currentImages{
		PosterURL:   resolved.parentItem.PosterPath,
		BackdropURL: resolved.parentItem.BackdropPath,
		LogoURL:     resolved.parentItem.LogoPath,
	}
	// A season owns its poster and backdrop independently of the parent
	// series. Preserve empty values too so the UI cannot label the series
	// artwork as current.
	if resolved.season != nil {
		current.PosterURL = resolved.season.PosterPath
		current.BackdropURL = resolved.season.BackdropPath
	}
	// An episode shows only its still.
	if resolved.episode != nil {
		current = currentImages{StillURL: resolved.episode.StillPath}
	}

	return AdminItemImagesView{
		Images:         entries,
		Current:        current,
		ProviderErrors: providerErrors,
	}, nil
}

type AdminItemImageResult = applyItemImageResponse
type AdminItemImageRequest = applyItemImageRequest

// ApplyAdminItemImage applies a provider image, or for a movie or series one
// of the local sidecar images the list offered.
func (h *AdminImageHandler) ApplyAdminItemImage(ctx context.Context, contentID string, req AdminItemImageRequest) (AdminItemImageResult, error) {
	return h.applyItemImage(ctx, contentID, req, true)
}

func (h *AdminImageHandler) applyItemImage(ctx context.Context, contentID string, req AdminItemImageRequest, allowLocal bool) (AdminItemImageResult, error) {
	if req.OriginalURL == "" || req.Type == "" {
		return AdminItemImageResult{}, apiError(http.StatusBadRequest, "bad_request", "original_url and type are required")
	}

	resolved, err := h.resolveContentID(ctx, contentID)
	if err != nil {
		if errors.Is(err, catalog.ErrItemNotFound) {
			return AdminItemImageResult{}, apiError(http.StatusNotFound, "not_found", "Item not found")
		}
		slog.ErrorContext(ctx, "admin images: resolve content ID failed", "component", "api", "content_id", contentID, "error", err)
		return AdminItemImageResult{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to resolve item")
	}

	imageType := metadata.ImageTypeFromString(req.Type)
	// Episodes only have stills. Clients historically sent "poster" here (the
	// old flow silently dropped it), so coerce rather than reject.
	if resolved.contentType == "episode" {
		imageType = metadata.ImageStill
	}
	// Reject unsupported target/image combinations before spending a download
	// and an S3 upload on an image that can never be published.
	if err := catalog.ValidateArtworkSelectionTarget(resolved.contentType, metadata.ImageTypeToString(imageType)); err != nil {
		return AdminItemImageResult{}, apiError(http.StatusBadRequest, "unsupported_image_type",
			fmt.Sprintf("%s items do not accept %s images", resolved.contentType, metadata.ImageTypeToString(imageType)))
	}
	var result *metadata.ApplyItemImageResult
	switch {
	case allowLocal && metadata.IsLocalImageSource(req.OriginalURL):
		result, err = h.cacheLocalItemImage(ctx, contentID, resolved, imageType, req.OriginalURL)
	case allowLocal && metadata.IsUploadedImageSource(req.OriginalURL):
		result, err = currentUploadedImage(resolved, imageType, req.OriginalURL)
	default:
		result, err = h.cacheProviderItemImage(ctx, contentID, resolved, imageType, req)
	}
	if err != nil {
		return AdminItemImageResult{}, err
	}
	return h.publishItemImage(ctx, contentID, resolved, imageType, result, req.OriginalURL)
}

// UploadAdminItemImage caches an image an admin uploaded and applies it like
// a chosen image, with the images lock: a poster, backdrop or logo of a movie
// or series, a season's poster or backdrop, or an episode's still. It is stored beside the item's local
// sidecar artwork, and the list offers it as a local choice while the item
// shows it.
func (h *AdminImageHandler) UploadAdminItemImage(ctx context.Context, contentID, imageTypeName string, data []byte) (AdminItemImageResult, error) {
	if len(data) == 0 {
		return AdminItemImageResult{}, apiError(http.StatusBadRequest, "bad_request", "Choose an image to upload")
	}
	if len(data) > metadata.MaxUploadedImageBytes {
		return AdminItemImageResult{}, apiError(http.StatusBadRequest, "bad_request", "Images can be at most 10 MiB")
	}
	resolved, err := h.resolveContentID(ctx, contentID)
	if err != nil {
		if errors.Is(err, catalog.ErrItemNotFound) {
			return AdminItemImageResult{}, apiError(http.StatusNotFound, "not_found", "Item not found")
		}
		slog.ErrorContext(ctx, "admin images: resolve content ID failed", "component", "api", "content_id", contentID, "error", err)
		return AdminItemImageResult{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to resolve item")
	}
	if !offersLocalImages(resolved.parentItem.Type) {
		return AdminItemImageResult{}, apiError(http.StatusBadRequest, "bad_request", "Images can only be uploaded for movies, series, seasons and episodes")
	}
	// ImageTypeFromString reads an unknown name as a poster.
	imageType := metadata.ImageTypeFromString(imageTypeName)
	if metadata.ImageTypeToString(imageType) != imageTypeName || !slices.Contains(uploadableImageTypesFor(resolved), imageType) {
		if resolved.episode != nil {
			return AdminItemImageResult{}, apiError(http.StatusBadRequest, "unsupported_image_type", "Upload a still")
		}
		return AdminItemImageResult{}, apiError(http.StatusBadRequest, "unsupported_image_type", "Upload a poster, backdrop or logo")
	}
	if err := catalog.ValidateArtworkSelectionTarget(resolved.contentType, metadata.ImageTypeToString(imageType)); err != nil {
		return AdminItemImageResult{}, apiError(http.StatusBadRequest, "unsupported_image_type",
			fmt.Sprintf("%s items do not accept %s images", resolved.contentType, metadata.ImageTypeToString(imageType)))
	}
	var seasonNumber, episodeNumber *int
	switch {
	case resolved.season != nil:
		seasonNumber = new(resolved.season.SeasonNumber)
	case resolved.episode != nil:
		seasonNumber = new(resolved.episode.SeasonNumber)
		episodeNumber = new(resolved.episode.EpisodeNumber)
	}
	uploaded, err := h.imageSvc.ApplyUploadedItemImage(ctx, metadata.ApplyUploadedItemImageRequest{
		ContentID:     resolved.parentItem.ContentID,
		ContentType:   resolved.parentItem.Type,
		ImageType:     imageType,
		SeasonNumber:  seasonNumber,
		EpisodeNumber: episodeNumber,
		Data:          data,
	})
	switch {
	case errors.Is(err, metadata.ErrUnsupportedUploadedImage):
		return AdminItemImageResult{}, apiError(http.StatusBadRequest, "bad_request", "The file is not a JPEG, PNG or WebP image")
	case errors.Is(err, metadata.ErrImageUploadUnavailable):
		return AdminItemImageResult{}, apiError(http.StatusServiceUnavailable, "service_unavailable", "Uploading images needs artwork storage")
	case err != nil:
		slog.ErrorContext(ctx, "admin images: upload failed", "component", "api", "content_id", contentID, "error", err)
		return AdminItemImageResult{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to upload image")
	}
	return h.publishItemImage(ctx, contentID, resolved, imageType, &uploaded.ApplyItemImageResult, uploaded.SourcePath)
}

// uploadableImageTypes are the image types an admin can upload for a movie,
// series or season, the slots the picker offers. An episode takes a still.
var uploadableImageTypes = []metadata.ImageType{metadata.ImagePoster, metadata.ImageBackdrop, metadata.ImageLogo}

func uploadableImageTypesFor(resolved *resolvedItem) []metadata.ImageType {
	if resolved.episode != nil {
		return []metadata.ImageType{metadata.ImageStill}
	}
	return uploadableImageTypes
}

// episodeProviderIDs is the episode's own ID at each provider that has one.
func episodeProviderIDs(ep *models.Episode) map[string]string {
	ids := make(map[string]string)
	for slug, id := range map[string]string{contentid.ProviderTMDB: ep.TmdbID, contentid.ProviderTVDB: ep.TvdbID, contentid.ProviderIMDB: ep.ImdbID} {
		if id != "" {
			ids[slug] = id
		}
	}
	return ids
}

// publishItemImage publishes a cached image as the target's artwork, records
// its source and locks that image's slot on the target.
func (h *AdminImageHandler) publishItemImage(ctx context.Context, contentID string, resolved *resolvedItem, imageType metadata.ImageType, result *metadata.ApplyItemImageResult, sourcePath string) (AdminItemImageResult, error) {
	err := h.detailSvc.PublishArtworkSelection(ctx, catalog.ArtworkSelection{
		TargetType:      resolved.contentType,
		TargetContentID: contentID,
		ImageType:       metadata.ImageTypeToString(imageType),
		StoredPath:      result.StoredPath,
		SourcePath:      sourcePath,
		Thumbhash:       result.Thumbhash,
	})
	if err != nil {
		slog.ErrorContext(ctx, "admin images: persist failed", "component", "api", "content_id", contentID, "error", err)
		// Re-applying the image the target shows, or uploading its bytes
		// again, publishes the revision it already serves: leave that one be.
		if shownPath, _, _ := shownArtwork(resolved, imageType); result.StoredPath != shownPath {
			// A request that ends early must not stop the cleanup it caused.
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			if cleanupErr := h.detailSvc.QueueArtworkRevisionGC(
				cleanupCtx, result.StoredPath, metadata.ImageTypeToString(imageType), time.Now().Add(time.Hour),
			); cleanupErr != nil {
				slog.ErrorContext(ctx, "admin images: failed to queue unpublished artwork cleanup", "component", "api",
					"content_id", contentID, "stored_path", result.StoredPath, "error", cleanupErr)
			}
		}
		switch {
		case errors.Is(err, catalog.ErrItemNotFound),
			errors.Is(err, catalog.ErrSeasonNotFound),
			errors.Is(err, catalog.ErrEpisodeNotFound):
			return AdminItemImageResult{}, apiError(http.StatusNotFound, "not_found", "Item not found")
		default:
			return AdminItemImageResult{}, apiError(http.StatusInternalServerError, "internal_error", "Image cached but failed to update item")
		}
	}

	// Evict first: clients refetch Home as soon as the metadata event arrives.
	publishCatalogItemChanged(ctx, h.EventBus, contentID, resolved.parentItem.ContentID)
	publishEventMetadataUpdate(ctx, h.EventsHub, 0, contentID)
	if resolved.parentItem.ContentID != contentID {
		publishEventMetadataUpdate(ctx, h.EventsHub, 0, resolved.parentItem.ContentID)
	}

	imageURL := ""
	if h.imageResolver != nil {
		imageURL = h.imageResolver.ResolveImageURL(ctx, result.StoredPath, "original")
	}

	return AdminItemImageResult{
		ContentID:  contentID,
		StoredPath: result.StoredPath,
		Thumbhash:  result.Thumbhash,
		ImageURL:   imageURL,
		Revision:   result.Revision,
	}, nil
}

// cacheProviderItemImage downloads and caches a provider or HTTP(S) image.
func (h *AdminImageHandler) cacheProviderItemImage(ctx context.Context, contentID string, resolved *resolvedItem, imageType metadata.ImageType, req AdminItemImageRequest) (*metadata.ApplyItemImageResult, error) {
	providerID := req.ProviderID
	if providerID == "" {
		providerID = primaryProvider(resolved.parentItem)
	}

	// Use the parent item's ContentID for S3 key construction. Season /
	// episode numbers (when present) scope the S3 key beneath the series
	// prefix so siblings do not collide.
	cacheContentID := findBestContentID(resolved.parentItem, providerID)
	var seasonNumber, episodeNumber *int
	switch resolved.contentType {
	case "season":
		if resolved.season != nil {
			seasonNumber = new(resolved.season.SeasonNumber)
		}
	case "episode":
		if resolved.episode != nil {
			seasonNumber = new(resolved.episode.SeasonNumber)
			episodeNumber = new(resolved.episode.EpisodeNumber)
		}
	}

	// Only acting admins reach this call. Like the history-import sources an
	// admin configures, the image an admin applies may be on the server's local
	// network; netguard still refuses blocked addresses
	// (docs/architecture/outbound-address-guard.md).
	result, err := h.imageSvc.ApplyItemImage(netguard.WithPrivateAccess(ctx), metadata.ApplyItemImageRequest{
		OriginalURL:   req.OriginalURL,
		ProviderID:    providerID,
		ContentType:   resolved.parentItem.Type,
		ContentID:     cacheContentID,
		ImageType:     imageType,
		SeasonNumber:  seasonNumber,
		EpisodeNumber: episodeNumber,
	})
	if err != nil {
		slog.ErrorContext(ctx, "admin images: apply failed", "component", "api", "content_id", contentID, "error", err)
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to apply image")
	}
	return result, nil
}

// cacheLocalItemImage caches one of the local sidecar images the list offered
// for a movie or series.
func (h *AdminImageHandler) cacheLocalItemImage(ctx context.Context, contentID string, resolved *resolvedItem, imageType metadata.ImageType, sourceURL string) (*metadata.ApplyItemImageResult, error) {
	if resolved.season != nil || resolved.episode != nil || !offersLocalImages(resolved.parentItem.Type) {
		return nil, apiError(http.StatusBadRequest, "bad_request", "Local images can only be applied to movies and series")
	}
	item := resolved.parentItem
	folderID, err := h.resolveImageFolderID(ctx, item.ContentID)
	if err != nil {
		slog.ErrorContext(ctx, "admin images: resolve folder failed", "component", "api", "content_id", contentID, "error", err)
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Could not determine library for item")
	}
	result, err := h.imageSvc.ApplyLocalItemImage(ctx, metadata.ApplyLocalItemImageRequest{
		ContentID:   item.ContentID,
		ContentType: item.Type,
		FolderID:    folderID,
		ImageType:   imageType,
		SourceURL:   sourceURL,
	})
	if errors.Is(err, metadata.ErrLocalImageNotOffered) {
		return nil, apiError(http.StatusBadRequest, "bad_request", "The image is not one of this item's local images")
	}
	if err != nil {
		slog.ErrorContext(ctx, "admin images: local apply failed", "component", "api", "content_id", contentID, "error", err)
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to apply image")
	}
	return result, nil
}

// shownArtwork returns the stored path, source and thumbhash of the image of
// imageType the target shows. Episodes have none here.
func shownArtwork(resolved *resolvedItem, imageType metadata.ImageType) (storedPath, sourcePath, thumbhash string) {
	if resolved.season != nil {
		switch imageType {
		case metadata.ImagePoster:
			return resolved.season.PosterPath, resolved.season.PosterSourcePath, resolved.season.PosterThumbhash
		case metadata.ImageBackdrop:
			return resolved.season.BackdropPath, resolved.season.BackdropSourcePath, resolved.season.BackdropThumbhash
		}
		return "", "", ""
	}
	if resolved.episode != nil {
		if imageType == metadata.ImageStill {
			return resolved.episode.StillPath, resolved.episode.StillSourcePath, resolved.episode.StillThumbhash
		}
		return "", "", ""
	}
	item := resolved.parentItem
	switch imageType {
	case metadata.ImagePoster:
		return item.PosterPath, item.PosterSourcePath, item.PosterThumbhash
	case metadata.ImageBackdrop:
		return item.BackdropPath, item.BackdropSourcePath, item.BackdropThumbhash
	case metadata.ImageLogo:
		return item.LogoPath, item.LogoSourcePath, ""
	}
	return "", "", ""
}

// shownUploads lists the uploaded images a movie, series, season or episode
// shows, as local choices whose URL is still the stored path.
func shownUploads(resolved *resolvedItem) []itemImageEntry {
	if !offersLocalImages(resolved.parentItem.Type) {
		return nil
	}
	var entries []itemImageEntry
	for _, imageType := range uploadableImageTypesFor(resolved) {
		storedPath, sourcePath, _ := shownArtwork(resolved, imageType)
		if storedPath == "" || !metadata.IsUploadedImageSource(sourcePath) {
			continue
		}
		entries = append(entries, itemImageEntry{
			ProviderID:  metadata.LocalImageProviderID,
			URL:         storedPath,
			OriginalURL: sourcePath,
			Type:        metadata.ImageTypeToString(imageType),
		})
	}
	return entries
}

// currentUploadedImage re-applies the uploaded image the target shows. An
// upload is stored nowhere else, so any other upload:// source cannot be
// applied.
func currentUploadedImage(resolved *resolvedItem, imageType metadata.ImageType, sourceURL string) (*metadata.ApplyItemImageResult, error) {
	storedPath, sourcePath, thumbhash := shownArtwork(resolved, imageType)
	if storedPath == "" || sourcePath != sourceURL {
		return nil, apiError(http.StatusBadRequest, "bad_request", "The image is not one this item shows; upload it again")
	}
	return &metadata.ApplyItemImageResult{StoredPath: storedPath, Thumbhash: thumbhash}, nil
}

// resolveImageFolderID finds the primary library folder for a content ID.
func (h *AdminImageHandler) resolveImageFolderID(ctx context.Context, contentID string) (int, error) {
	if h.folders == nil {
		return 0, nil
	}
	folderID, err := h.folders.GetFolderIDForItem(ctx, contentID)
	if err != nil {
		return 0, fmt.Errorf("resolving folder for %s: %w", contentID, err)
	}
	return folderID, nil
}

// primaryProvider returns the primary provider slug for a media item.
func primaryProvider(item *models.MediaItem) string {
	if item.TmdbID != "" {
		return "tmdb"
	}
	if item.TvdbID != "" {
		return "tvdb"
	}
	return ""
}

// findBestContentID returns the best provider-specific ID for S3 key construction.
func findBestContentID(item *models.MediaItem, providerID string) string {
	switch providerID {
	case "tmdb":
		if item.TmdbID != "" {
			return item.TmdbID
		}
	case "tvdb":
		if item.TvdbID != "" {
			return item.TvdbID
		}
	}
	if item.TmdbID != "" {
		return item.TmdbID
	}
	if item.TvdbID != "" {
		return item.TvdbID
	}
	return item.ContentID
}

type AdminImageEntryView = itemImageEntry
type AdminCurrentImagesView = currentImages

// ArtworkRestored announces artwork a backup restore published for
// contentID (a season's parentContentID is its series), as an upload does.
func (h *AdminImageHandler) ArtworkRestored(ctx context.Context, contentID, parentContentID string) {
	publishCatalogItemChanged(ctx, h.EventBus, contentID, parentContentID)
	publishEventMetadataUpdate(ctx, h.EventsHub, 0, contentID)
	if parentContentID != "" && parentContentID != contentID {
		publishEventMetadataUpdate(ctx, h.EventsHub, 0, parentContentID)
	}
}
