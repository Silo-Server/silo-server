package jellycompat

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/artworkserve"
	"github.com/Silo-Server/silo-server/internal/artworkurl"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/netguard"
	"github.com/jackc/pgx/v5"
)

// ImagesHandler serves Jellyfin-compatible image routes.
const compatImagePrimary = "Primary"

// Jellyfin image types for a movie's or series' artwork beyond the poster,
// backdrop and logo. Jellyfin calls clear art "Art".
const (
	compatImageThumb  = "Thumb"
	compatImageBanner = "Banner"
	compatImageArt    = "Art"
	compatImageLogo   = "Logo"
	compatImageDisc   = "Disc"
)

type ImagesHandler struct {
	content    ContentService
	codec      *ResourceIDCodec
	sessions   *SessionStore
	keyAuth    *AdminAPIKeyAuthenticator
	personRepo imagePersonRepository
	detailSvc  *catalog.DetailService
	// backdrops lists the backdrops after an item's primary for
	// Backdrop/{index}; the detail service in production.
	backdrops   extraBackdropSource
	itemRepo    imageItemRepository
	folderRepo  imageFolderRepository
	seasonRepo  imageSeasonRepository
	episodeRepo imageEpisodeRepository
	// extraRepo resolves a local extra's image; nil serves none.
	extraRepo    imageExtraRepository
	accessFilter AccessFilterResolver
	// libraryArtwork resolves library poster and collection artwork keys.
	libraryArtwork LibraryArtworkResolver
	imageTags      *imageTagSigner
	httpClient     *http.Client
	// userAvatars serves Jellyfin user avatars; nil answers every user 404.
	userAvatars *compatUserAvatars
	// collections is optional; when set, BoxSet (library collection) artwork
	// resolves durably from the collection store.
	collections collectionSource
	// collectionPosters is optional; when set, BoxSet artwork includes each
	// viewer's collage (see ItemsHandler.collectionPosters).
	collectionPosters CollectionPosterResolver
	// frontendFS is optional; when set, app-relative artwork references (bundled
	// collection-template posters like "/images/collection-templates/x.jpg") are
	// served straight from the embedded frontend assets. Without it those paths
	// have no fetchable origin on the compat surface.
	frontendFS fs.FS
	// artworkStore decides which proxied URLs may reach the local network;
	// see Dependencies.ArtworkStore. It is also where the route reads the bytes
	// it streams.
	artworkStore blobstore.Store
	// streamStored answers a stored image with its bytes instead of a redirect;
	// see Dependencies.StreamStoredArtwork.
	streamStored bool
	// artworkRepair queues the repair of a missing catalog object a streamed
	// request finds. Nil queues none.
	artworkRepair artworkserve.Repairer
	// localizedSlots lists the paths an item slot can show in other languages;
	// the detail service in production. Nil matches the base image only.
	localizedSlots localizedSlotSource
	// now is the clock for header arithmetic; nil reads time.Now.
	now func() time.Time
}

// localizedSlotSource lists every image path a slot can show in any stored
// language.
type localizedSlotSource interface {
	LocalizedSlotPaths(ctx context.Context, base catalog.LocalizedSlotBase, chain []catalog.ImageSlot) ([]catalog.SlotPath, error)
}

type extraBackdropSource interface {
	ExtraBackdropPaths(ctx context.Context, contentIDs []string) (map[string][]string, error)
}

type imageItemRepository interface {
	GetByID(ctx context.Context, contentID string) (*models.MediaItem, error)
	EnsureAccessible(ctx context.Context, contentID string, filter catalog.AccessFilter) error
}

type imagePersonRepository interface {
	Get(ctx context.Context, id int64) (*models.Person, error)
	EnsureAccessible(ctx context.Context, id int64, filter catalog.AccessFilter) error
}

type imageSeasonRepository interface {
	GetByID(ctx context.Context, contentID string) (*models.Season, error)
}

type imageEpisodeRepository interface {
	GetByID(ctx context.Context, contentID string) (*models.Episode, error)
}

type imageExtraRepository interface {
	GetByID(ctx context.Context, contentID string) (*models.MediaExtra, error)
}

type imageItemArtworkRepository interface {
	GetArtworkByID(ctx context.Context, contentID string) (*models.MediaItem, error)
}

type imageEpisodeArtworkRepository interface {
	GetArtworkByID(ctx context.Context, contentID string) (*models.Episode, error)
}

type imageSeasonArtworkRepository interface {
	GetArtworkByID(ctx context.Context, contentID string) (*models.Season, error)
}

type imageExtraArtworkRepository interface {
	GetArtworkByID(ctx context.Context, contentID string) (*models.MediaExtra, error)
}

func (h *ImagesHandler) getItemArtwork(ctx context.Context, contentID string) (*models.MediaItem, error) {
	if repo, ok := h.itemRepo.(imageItemArtworkRepository); ok {
		return repo.GetArtworkByID(ctx, contentID)
	}
	return h.itemRepo.GetByID(ctx, contentID)
}

func (h *ImagesHandler) getEpisodeArtwork(ctx context.Context, contentID string) (*models.Episode, error) {
	if repo, ok := h.episodeRepo.(imageEpisodeArtworkRepository); ok {
		return repo.GetArtworkByID(ctx, contentID)
	}
	return h.episodeRepo.GetByID(ctx, contentID)
}

func (h *ImagesHandler) getSeasonArtwork(ctx context.Context, contentID string) (*models.Season, error) {
	if repo, ok := h.seasonRepo.(imageSeasonArtworkRepository); ok {
		return repo.GetArtworkByID(ctx, contentID)
	}
	return h.seasonRepo.GetByID(ctx, contentID)
}

func (h *ImagesHandler) getExtraArtwork(ctx context.Context, contentID string) (*models.MediaExtra, error) {
	if repo, ok := h.extraRepo.(imageExtraArtworkRepository); ok {
		return repo.GetArtworkByID(ctx, contentID)
	}
	return h.extraRepo.GetByID(ctx, contentID)
}

type imageFolderRepository interface {
	GetByID(ctx context.Context, id int) (*models.MediaFolder, error)
}

// NewImagesHandler creates a Jellyfin-compatible image route handler.
func NewImagesHandler(content ContentService, codec *ResourceIDCodec, sessions *SessionStore, personRepo *catalog.PersonRepository, detailSvc *catalog.DetailService, itemRepo *catalog.ItemRepository, folderRepo *catalog.FolderRepository, seasonRepo *catalog.SeasonRepository, episodeRepo *catalog.EpisodeRepository, accessFilter AccessFilterResolver, libraryArtwork LibraryArtworkResolver, imageTagSecret string, httpClient *http.Client) *ImagesHandler {
	if httpClient == nil {
		httpClient = newCompatImageClient()
	}
	// A nil concrete repository has to stay nil in the interface field, or the
	// nil checks guarding the person route would see a non-nil interface holding
	// a nil pointer and dereference it.
	var persons imagePersonRepository
	if personRepo != nil {
		persons = personRepo
	}
	var backdrops extraBackdropSource
	var localizedSlots localizedSlotSource
	if detailSvc != nil {
		backdrops = detailSvc
		localizedSlots = detailSvc
	}
	return &ImagesHandler{
		content:        content,
		codec:          codec,
		sessions:       sessions,
		personRepo:     persons,
		detailSvc:      detailSvc,
		backdrops:      backdrops,
		localizedSlots: localizedSlots,
		now:            time.Now,
		itemRepo:       itemRepo,
		folderRepo:     folderRepo,
		seasonRepo:     seasonRepo,
		episodeRepo:    episodeRepo,
		accessFilter:   accessFilter,
		libraryArtwork: libraryArtwork,
		imageTags:      newImageTagSigner(imageTagSecret),
		httpClient:     httpClient,
	}
}

// HandleItemImage serves item artwork through compat-owned routes.
func (h *ImagesHandler) HandleItemImage(w http.ResponseWriter, r *http.Request) {
	// Every response of the route, errors and 304s included, names what it
	// varies on, so a shared cache never answers a session's request with an
	// anonymous entry.
	setCompatImageVary(w.Header(), h.streamStored)
	session := SessionFromContext(r.Context())

	routeID := chiURLParam(r, "id")
	imageType := chiURLParam(r, "imageType")
	imageSize := compatRequestImageSize(r, imageType)
	tag := compatImageRequestTag(r)
	backdropIndex := compatBackdropIndex(r, imageType)
	if canonicalRouteID, ok := canonicalCompatImageRouteID(h.codec, routeID); ok {
		routeID = canonicalRouteID
		r = withCompatImageProxyRouteRequest(r)
	}

	// The synthetic Collections library tile and individual BoxSets resolve to
	// generated or bundled artwork that the URL-redirect path below cannot serve,
	// so they own a dedicated handler that authorizes via the signed tag or the
	// session and writes bytes directly.
	if isCollectionsViewID(routeID) {
		h.serveCollectionsViewImage(w, r, imageType, tag)
		return
	}
	if collectionID, err := h.codec.DecodeStringID(EncodedIDCollection, routeID); err == nil {
		h.serveCollectionImage(w, r, routeID, imageType, tag, collectionID)
		return
	}

	// Person IDs and unsigned tags are public identifiers, not authority.
	// Headshots require a signed tag (minted only where a visible credit was
	// served) or a session with a visible credit.
	if personID, err := h.codec.DecodeIntID(EncodedIDPerson, routeID); err == nil {
		if session == nil {
			if token, ok := ExtractToken(r); ok {
				session, _, _ = resolveCompatToken(r.Context(), h.sessions, h.keyAuth, token)
			}
		}
		h.handlePersonImage(w, r, session, routeID, imageType, tag, personID)
		return
	}

	if libraryID, err := h.codec.DecodeIntID(EncodedIDLibrary, routeID); err == nil {
		h.serveLibraryImage(w, r, routeID, int(libraryID), imageType, tag)
		return
	}

	if session == nil {
		if token, ok := ExtractToken(r); ok {
			session, _, _ = resolveCompatToken(r.Context(), h.sessions, h.keyAuth, token)
		}
	}

	contentID, err := decodeContentID(h.codec, routeID)
	if err != nil {
		writeError(w, http.StatusNotFound, "NotFound", "Item not found")
		return
	}

	// Jellyfin serves item artwork to anyone who asks (200/404, never 401):
	// players can't attach auth headers to <img> requests, and the tag is only
	// a cache hint, never checked. Clients keep tags from cached lists after a
	// metadata refresh rotates them, and some send none, so neither a missing
	// nor a stale tag may withhold an image that exists. The session's access
	// filter only narrows what a signed-in viewer is shown; it is not what
	// protects artwork, which anonymous requests can already fetch.
	var selected imageSelection
	if session == nil {
		selected, _, err = h.resolveCatalogImageURL(r.Context(), contentID, imageType, backdropIndex, imageSize, tag, nil)
	} else {
		selected, err = h.resolveItemImageURL(r.Context(), session, contentID, imageType, tag, r)
	}
	if err != nil {
		if errors.Is(err, errImageUnavailable) {
			writeError(w, http.StatusServiceUnavailable, "ServiceUnavailable", "Image unavailable")
			return
		}
		writeCompatUpstreamError(w, err)
		return
	}
	if selected.resolved.URL == "" {
		writeError(w, http.StatusNotFound, "NotFound", "Image not found")
		return
	}
	selected.sessionDecided = session != nil
	h.deliverImage(w, r, selected)
}

// handlePersonImage serves person photo images. A signed tag authorizes the
// request on its own, because Jellyfin Web loads images anonymously; without
// one, the session must see a credit for the person.
func (h *ImagesHandler) handlePersonImage(w http.ResponseWriter, r *http.Request, session *Session, routeID, imageType, tag string, personID int64) {
	if imageType != compatImagePrimary || h.personRepo == nil || h.detailSvc == nil {
		writeError(w, http.StatusNotFound, "NotFound", "Image not found")
		return
	}
	var person *models.Person
	verified := false
	if tag != "" && h.imageTags != nil {
		if p, err := h.personRepo.Get(r.Context(), personID); err == nil && h.imageTags.Equal(personImageTagSeed(routeID, p.PhotoPath, p.PhotoThumbhash), tag) {
			person = p
			verified = true
		}
	}
	if person == nil {
		if session == nil {
			writeError(w, http.StatusNotFound, "NotFound", "Image not found")
			return
		}
		filter := catalog.AccessFilter{}
		if h.accessFilter != nil {
			filter = h.accessFilter(r.Context(), session.StreamAppUserID, session.ProfileID)
		}
		if err := h.personRepo.EnsureAccessible(r.Context(), personID, filter); err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				writeCompatUpstreamError(w, err)
				return
			}
			writeError(w, http.StatusNotFound, "NotFound", "Person not found")
			return
		}
	}
	if person == nil {
		p, err := h.personRepo.Get(r.Context(), personID)
		if err != nil {
			writeError(w, http.StatusNotFound, "NotFound", "Person not found")
			return
		}
		person = p
	}
	imageSize := compatRequestImageSize(r, imageType)
	// Headshots ride the profile ladder ({500, 300}), not the poster ladder,
	// which carries wider rungs. Resolving them as posters would name a
	// profile/w1000 key that is never generated — and the server-side ladder
	// fallback deliberately skips profile, so nothing would rescue it.
	resolvedImage := compatPresignImageWithExpiry(h.detailSvc, r.Context(), person.PhotoPath, artworkkey.ImageProfile, imageSize)
	if resolvedImage.URL == "" {
		writeError(w, http.StatusNotFound, "NotFound", "Image not found")
		return
	}
	h.deliverImage(w, r, imageSelection{resolved: resolvedImage, matched: verified, sessionDecided: !verified})
}

// imageSelection is the image a request will be answered with.
type imageSelection struct {
	resolved catalog.ResolvedImageURL
	// matched is true when the request's tag, or a signed capability, named this
	// image.
	matched bool
	// sessionDecided is true when a session, not a tag, granted access: a shared
	// cache must not keep the response.
	sessionDecided bool
	// original is the stored original of an image that resolved to a smaller
	// rendition. Where the route reads the store, the rendition may be missing
	// (an image restored without them), and the original answers instead.
	original catalog.ResolvedImageURL
}

// exact reports that the response may carry a long header: the request named
// the image, the store returned the rung the request maps to, and the stored
// key never changes its bytes.
func (s imageSelection) exact() bool {
	return s.matched && s.resolved.Exact && s.resolved.Key != "" && artworkkey.Immutable(s.resolved.Key)
}

// Image route kinds, which pick the slot chain of an image type.
const (
	imageKindItem    = "item"
	imageKindSeason  = "season"
	imageKindEpisode = "episode"
	imageKindExtra   = "extra"
)

// imageSlotChain is the one table of the fallback order each image route
// follows: the slots whose first resolvable image answers the request. The
// extra backdrops of an item (Backdrop with an index above 0) are not a chain;
// the route reads them by index. A nil chain serves nothing.
func imageSlotChain(kind, imageType string, backdropIndex int) []catalog.ImageSlot {
	self := func(field catalog.ImageSlotField) catalog.ImageSlot {
		return catalog.ImageSlot{Owner: catalog.SlotSelf, Field: field}
	}
	parent := func(field catalog.ImageSlotField) catalog.ImageSlot {
		return catalog.ImageSlot{Owner: catalog.SlotParent, Field: field}
	}
	switch kind {
	case imageKindItem:
		switch imageType {
		case compatImagePrimary:
			return []catalog.ImageSlot{self(catalog.SlotPoster), self(catalog.SlotBackdrop)}
		case compatBackdropImageType:
			if backdropIndex > 0 {
				return nil
			}
			return []catalog.ImageSlot{self(catalog.SlotBackdrop), self(catalog.SlotPoster)}
		case compatImageThumb:
			return []catalog.ImageSlot{self(catalog.SlotThumb), self(catalog.SlotBackdrop), self(catalog.SlotPoster)}
		case compatImageLogo:
			return []catalog.ImageSlot{self(catalog.SlotLogo)}
		case compatImageBanner:
			return []catalog.ImageSlot{self(catalog.SlotBanner)}
		case compatImageArt:
			return []catalog.ImageSlot{self(catalog.SlotClearArt)}
		case compatImageDisc:
			return []catalog.ImageSlot{self(catalog.SlotDisc)}
		}
	case imageKindSeason:
		// A season's own backdrop wins over the series', as in season detail.
		backdrop := catalog.ImageSlot{Owner: catalog.SlotSelfThenParent, Field: catalog.SlotBackdrop}
		switch imageType {
		case compatImagePrimary:
			return []catalog.ImageSlot{self(catalog.SlotPoster), backdrop}
		case compatBackdropImageType, compatImageThumb:
			return []catalog.ImageSlot{backdrop, self(catalog.SlotPoster)}
		case compatImageLogo:
			return []catalog.ImageSlot{parent(catalog.SlotLogo)}
		}
	case imageKindEpisode, imageKindExtra:
		switch imageType {
		case compatImagePrimary:
			return []catalog.ImageSlot{self(catalog.SlotStill), parent(catalog.SlotBackdrop)}
		case compatBackdropImageType, compatImageThumb:
			return []catalog.ImageSlot{parent(catalog.SlotBackdrop), self(catalog.SlotStill)}
		case compatImageLogo:
			return []catalog.ImageSlot{parent(catalog.SlotLogo)}
		}
	}
	return nil
}

// imageSlotRequest is one item image request, once its rows are loaded.
type imageSlotRequest struct {
	kind          string
	contentID     string
	base          catalog.LocalizedSlotBase
	imageType     string
	backdropIndex int
	size          string
	tag           string
}

// resolveSlotPath resolves one stored path on the ladder of the slot that
// names it.
func (h *ImagesHandler) resolveSlotPath(ctx context.Context, path string, slot catalog.ImageSlot, size string) catalog.ResolvedImageURL {
	return compatPresignImageWithExpiry(h.detailSvc, ctx, path, slot.Field.LadderType(), size)
}

// tagNamesImage reports whether tag is the tag of the image at path in the
// route's slot.
func (h *ImagesHandler) tagNamesImage(contentID, imageType, path, tag string) bool {
	return h.imageTags.Equal(itemImageTagSeed(contentID, imageType, path), tag)
}

// selectSlotImage walks the slot's chain for the image the route shows, then
// decides whether the request's tag names it. A tag that names another image
// the slot can show in another language selects that image instead, also when
// the chain shows none; a tag that names none gets the image the route shows
// now, which is none when the chain has none.
func (h *ImagesHandler) selectSlotImage(ctx context.Context, req imageSlotRequest) (imageSelection, error) {
	typeWithIndex := compatImageCacheType(req.imageType, req.backdropIndex)
	if req.kind == imageKindItem && req.imageType == compatBackdropImageType && req.backdropIndex > 0 {
		if h.backdrops == nil {
			return imageSelection{}, nil
		}
		extras, err := h.backdrops.ExtraBackdropPaths(ctx, []string{req.contentID})
		if err != nil {
			// An unreadable backdrop list leaves the item with no such backdrop, so
			// the request is a 404 as it was before the route read tags (spec U11,
			// Keep: the 404 decisions stay). The failure is logged, not dropped.
			slog.WarnContext(ctx, "reading extra backdrops for the image route failed", "component", "jellycompat", "content_id", req.contentID, "error", err)
			return imageSelection{}, nil
		}
		if req.backdropIndex > len(extras[req.contentID]) {
			return imageSelection{}, nil
		}
		path := extras[req.contentID][req.backdropIndex-1]
		resolved := h.resolveSlotPath(ctx, path, catalog.ImageSlot{Owner: catalog.SlotSelf, Field: catalog.SlotBackdrop}, req.size)
		return imageSelection{resolved: resolved, matched: resolved.URL != "" && h.tagNamesImage(req.contentID, typeWithIndex, path, req.tag)}, nil
	}

	chain := imageSlotChain(req.kind, req.imageType, req.backdropIndex)
	var slotPath string
	var shown catalog.ResolvedImageURL
	for _, step := range chain {
		path := req.base.BasePath(step)
		if path == "" {
			continue
		}
		if resolved := h.resolveSlotPath(ctx, path, step, req.size); resolved.URL != "" {
			slotPath, shown = path, resolved
			break
		}
	}
	if shown.URL != "" && h.tagNamesImage(req.contentID, typeWithIndex, slotPath, req.tag) {
		return imageSelection{resolved: shown, matched: true}, nil
	}
	// A tag may name a localized image when the base chain shows none: lists
	// publish that tag whatever the base chain resolves.
	if req.tag == "" || req.backdropIndex != 0 || req.kind == imageKindExtra || h.localizedSlots == nil || len(chain) == 0 {
		return imageSelection{resolved: shown}, nil
	}
	candidates, err := h.localizedSlots.LocalizedSlotPaths(ctx, req.base, chain)
	if err != nil {
		return imageSelection{}, err
	}
	for _, candidate := range candidates {
		if !h.tagNamesImage(req.contentID, typeWithIndex, candidate.Path, req.tag) {
			continue
		}
		if resolved := h.resolveSlotPath(ctx, candidate.Path, candidate.Slot, req.size); resolved.URL != "" {
			return imageSelection{resolved: resolved, matched: true}, nil
		}
		break
	}
	return imageSelection{resolved: shown}, nil
}

func (h *ImagesHandler) resolveItemImageURL(ctx context.Context, session *Session, contentID, imageType, tag string, r *http.Request) (imageSelection, error) {
	if selected, ok, err := h.resolveItemImageURLFromRepos(ctx, session, contentID, imageType, tag, r); ok || err != nil {
		return selected, err
	}

	// The detail carries presigned URLs and no stored paths, so its image can
	// never match a tag and keeps today's delivery.
	detail, err := h.content.GetItemDetail(ctx, session, contentID, nil)
	if err != nil {
		return imageSelection{}, err
	}
	notFound := &HTTPError{StatusCode: http.StatusNotFound, Message: "Image not found"}
	urlOnly := func(imageURL string) (imageSelection, error) {
		return imageSelection{resolved: catalog.ResolvedImageURL{URL: imageURL}}, nil
	}
	switch imageType {
	case compatImagePrimary:
		return urlOnly(firstNonEmpty(detail.PosterURL, detail.BackdropURL))
	case compatBackdropImageType:
		if index := compatBackdropIndex(r, imageType); index > 0 {
			if detail.BackdropURL == "" || index >= len(detail.BackdropURLs) {
				return imageSelection{}, notFound
			}
			return urlOnly(detail.BackdropURLs[index])
		}
		return urlOnly(firstNonEmpty(detail.BackdropURL, detail.PosterURL))
	case compatImageThumb:
		return urlOnly(firstNonEmpty(detail.ThumbURL, detail.BackdropURL, detail.PosterURL))
	case compatImageLogo:
		return urlOnly(detail.LogoURL)
	case compatImageBanner:
		return urlOnly(detail.BannerURL)
	case compatImageArt:
		return urlOnly(detail.ClearArtURL)
	case compatImageDisc:
		return urlOnly(detail.DiscURL)
	default:
		return imageSelection{}, notFound
	}
}

func (h *ImagesHandler) resolveItemImageURLFromRepos(ctx context.Context, session *Session, contentID, imageType, tag string, r *http.Request) (imageSelection, bool, error) {
	access := catalog.AccessFilter{}
	if h.accessFilter != nil {
		access = h.accessFilter(ctx, session.StreamAppUserID, session.ProfileID)
	}
	return h.resolveCatalogImageURL(ctx, contentID, imageType, compatBackdropIndex(r, imageType), compatRequestImageSize(r, imageType), tag, &access)
}

// resolveCatalogImageURL resolves a movie, series, episode, season, or local
// extra image from the catalog. A non-nil access filter limits it to what that
// viewer may see; nil serves any item, as Jellyfin does for anonymous image
// GETs. The access check runs before any candidate is read or any tag is
// compared.
func (h *ImagesHandler) resolveCatalogImageURL(ctx context.Context, contentID, imageType string, backdropIndex int, imageSize, tag string, access *catalog.AccessFilter) (imageSelection, bool, error) {
	switch imageType {
	case compatImagePrimary, compatBackdropImageType, compatImageThumb, compatImageLogo, compatImageBanner, compatImageArt, compatImageDisc:
	default:
		// Nothing serves other types (Chapter, Screenshot, ...).
		return imageSelection{}, false, nil
	}
	// ensureAccessible checks the item (or an episode's or season's series)
	// against the viewer's filter. Without one it still hides the media types
	// the compat surface never exposes, which the filter would otherwise drop.
	ensureAccessible := func(item *models.MediaItem) error {
		if access == nil {
			if isCompatExcludedMediaType(item.Type) {
				return wrapCatalogError(catalog.ErrItemNotFound)
			}
			return nil
		}
		return wrapCatalogError(h.itemRepo.EnsureAccessible(ctx, item.ContentID, *access))
	}
	request := func(kind string, base catalog.LocalizedSlotBase) imageSlotRequest {
		return imageSlotRequest{kind: kind, contentID: contentID, base: base, imageType: imageType, backdropIndex: backdropIndex, size: imageSize, tag: tag}
	}

	if h.itemRepo != nil {
		if item, err := h.getItemArtwork(ctx, contentID); err == nil {
			if err := ensureAccessible(item); err != nil {
				return imageSelection{}, false, err
			}
			selected, err := h.selectSlotImage(ctx, request(imageKindItem, catalog.LocalizedSlotBase{Item: item}))
			if err != nil {
				return imageSelection{}, false, h.localizedSlotsError(err)
			}
			if selected.resolved.URL != "" {
				return selected, true, nil
			}
		} else if !errors.Is(err, catalog.ErrItemNotFound) {
			return imageSelection{}, false, wrapCatalogError(err)
		}
	}

	if h.episodeRepo != nil && h.itemRepo != nil {
		if episode, err := h.getEpisodeArtwork(ctx, contentID); err == nil {
			series, seriesErr := h.getItemArtwork(ctx, episode.SeriesID)
			if seriesErr != nil {
				if !errors.Is(seriesErr, catalog.ErrItemNotFound) {
					return imageSelection{}, false, wrapCatalogError(seriesErr)
				}
			} else {
				if err := ensureAccessible(series); err != nil {
					return imageSelection{}, false, err
				}
				selected, err := h.selectSlotImage(ctx, request(imageKindEpisode, catalog.LocalizedSlotBase{Episode: episode, Parent: series}))
				if err != nil {
					return imageSelection{}, false, h.localizedSlotsError(err)
				}
				if selected.resolved.URL != "" {
					return selected, true, nil
				}
			}
		} else if !errors.Is(err, catalog.ErrEpisodeNotFound) {
			return imageSelection{}, false, wrapCatalogError(err)
		}
	}

	if h.seasonRepo != nil && h.itemRepo != nil {
		if season, err := h.getSeasonArtwork(ctx, contentID); err == nil {
			series, seriesErr := h.getItemArtwork(ctx, season.SeriesID)
			if seriesErr != nil {
				if errors.Is(seriesErr, catalog.ErrItemNotFound) {
					return imageSelection{}, false, nil
				}
				return imageSelection{}, false, wrapCatalogError(seriesErr)
			}
			if err := ensureAccessible(series); err != nil {
				return imageSelection{}, false, err
			}
			selected, err := h.selectSlotImage(ctx, request(imageKindSeason, catalog.LocalizedSlotBase{Season: season, Parent: series}))
			if err != nil {
				return imageSelection{}, false, h.localizedSlotsError(err)
			}
			if selected.resolved.URL != "" {
				return selected, true, nil
			}
		} else if !errors.Is(err, catalog.ErrSeasonNotFound) {
			return imageSelection{}, false, wrapCatalogError(err)
		}
	}

	return h.resolveExtraImageURL(ctx, request(imageKindExtra, catalog.LocalizedSlotBase{}), ensureAccessible)
}

// errImageUnavailable marks a failed read that leaves the route unable to say
// which image a tag names. The route answers it with 503: serving the base image
// would show the wrong language as if the tag had named it.
var errImageUnavailable = errors.New("image unavailable")

// localizedSlotsError wraps a failed localization read in errImageUnavailable.
func (h *ImagesHandler) localizedSlotsError(err error) error {
	return fmt.Errorf("%w: reading localized image candidates: %w", errImageUnavailable, err)
}

// resolveExtraImageURL resolves a local extra's image: its still, with its
// parent's backdrop and logo filling in as for an episode. Access is the
// parent's. An extra's image is never matched to another language's.
func (h *ImagesHandler) resolveExtraImageURL(ctx context.Context, req imageSlotRequest, ensureAccessible func(*models.MediaItem) error) (imageSelection, bool, error) {
	if h.extraRepo == nil || h.itemRepo == nil {
		return imageSelection{}, false, nil
	}
	extra, err := h.getExtraArtwork(ctx, req.contentID)
	if err != nil {
		if errors.Is(err, catalog.ErrExtraNotFound) {
			return imageSelection{}, false, nil
		}
		return imageSelection{}, false, wrapCatalogError(err)
	}
	parent, err := h.getItemArtwork(ctx, extra.ParentID)
	if err != nil {
		if errors.Is(err, catalog.ErrItemNotFound) {
			return imageSelection{}, false, nil
		}
		return imageSelection{}, false, wrapCatalogError(err)
	}
	if err := ensureAccessible(parent); err != nil {
		return imageSelection{}, false, err
	}
	req.base = catalog.LocalizedSlotBase{Extra: extra, Parent: parent}
	selected, err := h.selectSlotImage(ctx, req)
	if err != nil {
		return imageSelection{}, false, h.localizedSlotsError(err)
	}
	return selected, selected.resolved.URL != "", nil
}

// resolveLibraryArtwork resolves an artwork-store key through the library
// artwork resolver; an unset resolver or a key without a link gives no URL.
func (h *ImagesHandler) resolveLibraryArtwork(ctx context.Context, key string) catalog.ResolvedImageURL {
	if key == "" || h.libraryArtwork == nil {
		return catalog.ResolvedImageURL{}
	}
	return h.libraryArtwork.ResolveLibraryArtwork(ctx, key)
}

// serveLibraryImage serves a library's poster. A tag that names the library's
// current poster authorizes the request on its own. A stale or missing tag
// gets the current poster only from a session that sees the library, as list
// responses show it; anything else is a 404.
func (h *ImagesHandler) serveLibraryImage(w http.ResponseWriter, r *http.Request, routeID string, libraryID int, imageType, tag string) {
	if imageType != compatImagePrimary || h.folderRepo == nil || h.libraryArtwork == nil {
		writeError(w, http.StatusNotFound, "NotFound", "Item not found")
		return
	}
	folder, err := h.folderRepo.GetByID(r.Context(), libraryID)
	if err != nil || folder.PosterPath == "" {
		writeError(w, http.StatusNotFound, "NotFound", "Item not found")
		return
	}
	matched := tag != "" && h.imageTags != nil && h.imageTags.Equal(
		imageTagSeed(routeID, compatImagePrimary, folder.PosterPath),
		tag,
	)
	if !matched {
		session := h.requestSession(r)
		if session == nil || h.content == nil {
			writeError(w, http.StatusNotFound, "NotFound", "Item not found")
			return
		}
		visible, err := visibleLibraryIDSet(r.Context(), h.content, session)
		if err != nil {
			writeCompatUpstreamError(w, err)
			return
		}
		if _, ok := visible[libraryID]; !ok {
			writeError(w, http.StatusNotFound, "NotFound", "Item not found")
			return
		}
	}
	resolved := h.resolveLibraryArtwork(r.Context(), folder.PosterPath)
	if resolved.URL == "" {
		writeError(w, http.StatusNotFound, "NotFound", "Image not found")
		return
	}
	h.deliverImage(w, r, imageSelection{resolved: resolved, matched: matched, sessionDecided: !matched})
}

// compatBackdropIndex reads /Items/{id}/Images/Backdrop/{index}. Other image
// types have a single image, so their index is ignored as it always was.
func compatBackdropIndex(r *http.Request, imageType string) int {
	if imageType != compatBackdropImageType {
		return 0
	}
	index, err := strconv.Atoi(chiURLParam(r, "index"))
	if err != nil || index < 0 {
		return 0
	}
	return index
}

// compatImageCacheType names a backdrop by its index (Backdrop/<n> for n > 0),
// so Backdrop/2 never selects or tags Backdrop/0's image.
func compatImageCacheType(imageType string, backdropIndex int) string {
	if backdropIndex > 0 {
		return imageType + "/" + strconv.Itoa(backdropIndex)
	}
	return imageType
}

// clock reads the handler's clock, time.Now when none is set.
func (h *ImagesHandler) clock() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

// redirectMaxAge is the whole seconds a client may keep a redirect to a link
// that expires at linkExpiresAt: the time left less a margin of the smaller of
// five minutes and half of it, so the client never follows a dead link. Zero
// means the link gives no safe lifetime.
func redirectMaxAge(linkExpiresAt, now time.Time) int {
	if linkExpiresAt.IsZero() {
		return 0
	}
	remaining := linkExpiresAt.Sub(now)
	if remaining <= 0 {
		return 0
	}
	margin := min(5*time.Minute, remaining/2)
	return int((remaining - margin) / time.Second)
}

// deliverImage answers with the selected image, by what the install can do:
//
//   - an image with no store key (a metadata-provider URL, a bundled asset)
//     goes through serveImageURL;
//   - a key the artwork routes do not serve is a 404 for every method;
//   - where the server streams stored artwork, and for a client that cannot
//     follow a redirect, the bytes come from the store;
//   - elsewhere the client is redirected, for a fixed time when the request
//     named the image and the link says how long it lives.
//
// A HEAD that would be streamed asks the store whether the object exists, and
// never reads it. A stored read that the store has not answered in
// compatStoredImageBudget answers 503. deliverStored does both.
func (h *ImagesHandler) deliverImage(w http.ResponseWriter, r *http.Request, selected imageSelection) {
	resolved := selected.resolved
	if resolved.Key == "" {
		h.serveImageURL(w, r, resolved.URL)
		return
	}
	if !artworkserve.Servable(resolved.Key) {
		writeError(w, http.StatusNotFound, "NotFound", "Image not found")
		return
	}
	if h.artworkStore == nil {
		h.serveImageURL(w, r, resolved.URL)
		return
	}
	if h.streams(r) {
		h.deliverStored(w, r, selected)
		return
	}
	if selected.exact() && r.Method != http.MethodHead && !strings.HasPrefix(resolved.URL, "/") {
		if maxAge := redirectMaxAge(resolved.LinkExpiresAt, h.clock()); maxAge >= 1 {
			if _, err := parseRemoteImageURL(resolved.URL); err != nil {
				writeError(w, http.StatusBadGateway, "UpstreamError", "Failed to load image")
				return
			}
			w.Header().Set("Cache-Control", "private, max-age="+strconv.Itoa(maxAge))
			http.Redirect(w, r, resolved.URL, http.StatusFound)
			return
		}
	}
	h.serveImageURL(w, r, resolved.URL)
}

func (h *ImagesHandler) serveImageURL(w http.ResponseWriter, r *http.Request, imageURL string) {
	apiRoute := strings.HasPrefix(imageURL, "/api/")
	// A HEAD asks only whether the image exists, and resolving it answered
	// that. Redirecting would send the HEAD to a URL presigned for GET, which
	// object stores reject, and proxying would fetch the whole image. Bundled
	// assets below answer HEAD themselves.
	if r.Method == http.MethodHead && (apiRoute || !strings.HasPrefix(imageURL, "/")) {
		if !apiRoute {
			if _, err := parseRemoteImageURL(imageURL); err != nil {
				writeError(w, http.StatusBadGateway, "UpstreamError", "Failed to load image")
				return
			}
		}
		setCompatImageRouteNoStore(w.Header())
		w.WriteHeader(http.StatusOK)
		return
	}
	// App-relative references (bundled collection-template posters) have no
	// remote origin to redirect or proxy to, so serve their bytes from the
	// embedded frontend assets instead.
	if strings.HasPrefix(imageURL, "/api/") {
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, imageURL, http.StatusFound)
		return
	}
	if strings.HasPrefix(imageURL, "/") {
		h.serveBundledAsset(w, r, imageURL)
		return
	}
	if shouldProxyCompatImageRequest(r) {
		h.proxyImageURL(w, r, imageURL)
		return
	}
	h.redirectImageURL(w, r, imageURL)
}

// serveBundledAsset serves an app-relative asset (e.g.
// "/images/collection-templates/x.jpg") straight from the embedded frontend
// filesystem. A missing FS or file degrades to a clean 404. The bytes change
// with the build, so they are revalidated on every use.
func (h *ImagesHandler) serveBundledAsset(w http.ResponseWriter, r *http.Request, assetPath string) {
	if h.frontendFS == nil {
		writeError(w, http.StatusNotFound, "NotFound", "Image not found")
		return
	}
	clean := path.Clean("/" + strings.TrimPrefix(assetPath, "/"))
	rel := strings.TrimPrefix(clean, "/")
	if rel == "" || strings.HasPrefix(rel, "../") {
		writeError(w, http.StatusNotFound, "NotFound", "Image not found")
		return
	}
	data, err := fs.ReadFile(h.frontendFS, rel)
	if err != nil {
		writeError(w, http.StatusNotFound, "NotFound", "Image not found")
		return
	}
	contentType := mime.TypeByExtension(path.Ext(rel))
	if contentType == "" {
		contentType = http.DetectContentType(data)
	}
	serveRevalidatedBytes(w, r, rel, contentType, data)
}

func (h *ImagesHandler) redirectImageURL(w http.ResponseWriter, r *http.Request, imageURL string) {
	if _, err := parseRemoteImageURL(imageURL); err != nil {
		writeError(w, http.StatusBadGateway, "UpstreamError", "Failed to load image")
		return
	}

	// Do not let clients cache the temporary redirect itself. The object-store
	// response can still carry its own cache headers after the client follows it.
	setCompatImageRouteNoStore(w.Header())
	http.Redirect(w, r, imageURL, http.StatusFound)
}

func (h *ImagesHandler) proxyImageURL(w http.ResponseWriter, r *http.Request, imageURL string) {
	target, err := parseRemoteImageURL(imageURL)
	if err != nil {
		writeError(w, http.StatusBadGateway, "UpstreamError", "Failed to load image")
		return
	}

	ctx := artworkurl.FetchContext(r.Context(), h.artworkStore, target.String())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		writeError(w, http.StatusBadGateway, "UpstreamError", "Failed to load image")
		return
	}
	copyConditionalImageRequestHeaders(req.Header, r.Header)

	client := h.httpClient
	if client == nil {
		client = newCompatImageClient()
	}
	resp, err := client.Do(req)
	if err != nil {
		writeError(w, http.StatusBadGateway, "UpstreamError", "Failed to load image")
		return
	}
	proxyImage(w, resp)
}

// newCompatImageClient returns the client proxied images are fetched with.
// Its netguard transport checks every address it dials, redirect hops
// included, so a stored metadata-provider URL cannot reach the server's own
// network; artworkurl.FetchContext trusts the artwork store's direct URLs.
func newCompatImageClient() *http.Client {
	return netguard.NewClient(30 * time.Second)
}

func parseRemoteImageURL(imageURL string) (*url.URL, error) {
	target, err := url.Parse(imageURL)
	if err != nil || target.Scheme == "" || target.Host == "" ||
		(target.Scheme != "http" && target.Scheme != "https") {
		return nil, errors.New("invalid remote image URL")
	}
	return target, nil
}
