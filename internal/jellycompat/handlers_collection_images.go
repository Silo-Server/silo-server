package jellycompat

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/models"
)

// collectionArtworkKey returns the stored artwork reference for the requested
// compat image type ("" when the collection has none of that type).
func collectionArtworkKey(c *models.LibraryCollection, imageType string) string {
	switch imageType {
	case compatImagePrimary:
		poster, _ := catalog.AssignedCollectionPoster(c)
		return poster.Path
	case compatBackdropImageType:
		return c.BackdropURL
	}
	return ""
}

// resolveCollectionArtwork resolves a collection artwork reference like the
// main API's presignGPURL: absolute and app-relative references pass through
// with no store key, bare keys resolve through the artwork resolver.
func (h *ImagesHandler) resolveCollectionArtwork(ctx context.Context, path string) catalog.ResolvedImageURL {
	path = strings.TrimSpace(path)
	if path == "" {
		return catalog.ResolvedImageURL{}
	}
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") || strings.HasPrefix(path, "/") {
		return catalog.ResolvedImageURL{URL: path}
	}
	return h.resolveLibraryArtwork(ctx, path)
}

// collectionImageTagSeed returns the tag seed boxSetFromCollection signs for the
// given collection and compat image type, plus whether that type is served at
// all. Primary always resolves (a generated poster backs collections without
// stored art); Backdrop only when a stored backdrop exists.
func collectionImageTagSeed(routeID, imageType string, c *models.LibraryCollection) (string, bool) {
	switch imageType {
	case compatImagePrimary:
		if key := strings.TrimSpace(collectionArtworkKey(c, compatImagePrimary)); key != "" {
			return imageTagSeed(routeID, compatImagePrimary, compatCardImageSize, key, "", time.Time{}), true
		}
		return imageTagSeed(routeID, compatImagePrimary, compatCardImageSize, generatedPosterSeed(c.Title), "", time.Time{}), true
	case compatBackdropImageType:
		if key := strings.TrimSpace(c.BackdropURL); key != "" {
			return imageTagSeed(routeID, compatBackdropImageType, compatCardImageSize, key, "", time.Time{}), true
		}
	}
	return "", false
}

// serveCollectionImage serves BoxSet artwork. It authorizes via the signed tag
// (a capability minted only for visible collections) or, when no tag is given,
// via an authenticated session whose libraries include the collection. Stored
// artwork is presigned/served as before. A collage tag serves the collage it
// names, and an untagged request the collage of the session's viewer.
// Collections without a usable poster fall back to a generated gradient poster
// captioned with the title.
func (h *ImagesHandler) serveCollectionImage(w http.ResponseWriter, r *http.Request, routeID, imageType, tag, collectionID string) {
	if h.collections == nil {
		writeError(w, http.StatusNotFound, "NotFound", "Item not found")
		return
	}
	collection, err := h.collections.GetByID(r.Context(), collectionID)
	if err != nil {
		if errors.Is(err, catalog.ErrLibraryCollectionNotFound) {
			writeError(w, http.StatusNotFound, "NotFound", "Item not found")
			return
		}
		writeCompatUpstreamError(w, err)
		return
	}
	if collection == nil || !strings.EqualFold(collection.Visibility, "visible") {
		writeError(w, http.StatusNotFound, "NotFound", "Item not found")
		return
	}

	if imageType == compatImagePrimary && h.serveTaggedCollage(w, r, collection, collectionID, routeID, tag) {
		return
	}

	seed, served := collectionImageTagSeed(routeID, imageType, collection)
	if !served {
		writeError(w, http.StatusNotFound, "NotFound", "Image not found")
		return
	}

	authorized := tag != "" && h.imageTags != nil && h.imageTags.Equal(seed, tag)
	var session *Session
	if !authorized {
		session = h.requestSession(r)
		ok, err := h.collectionVisibleToSession(r.Context(), session, collection)
		if err != nil {
			writeCompatUpstreamError(w, err)
			return
		}
		if !ok {
			writeError(w, http.StatusNotFound, "NotFound", "Item not found")
			return
		}
	}
	// A tag names the collection's own image; a session's untagged request does
	// not, and a session decided it.
	selection := imageSelection{matched: authorized, sessionDecided: !authorized}

	if key := collectionArtworkKey(collection, imageType); key != "" {
		if selected := h.resolveCollectionImage(r, key, imageType, selection); selected.resolved.URL != "" {
			h.deliverImage(w, r, selected)
			return
		}
	}

	if imageType != compatImagePrimary {
		writeError(w, http.StatusNotFound, "NotFound", "Image not found")
		return
	}
	// An untagged request authorized by its session gets that viewer's collage.
	// A request carrying the generated poster's tag keeps getting that poster.
	if session != nil && h.collectionPosters != nil && h.accessFilter != nil {
		access := withCompatAccessExclusions(h.accessFilter(r.Context(), session.StreamAppUserID, session.ProfileID))
		poster := h.collectionPosters.CollectionPosters(r.Context(), []*models.LibraryCollection{collection}, access)[collection.ID]
		if selected := h.resolveCollectionImage(r, poster.Path, imageType, selection); selected.resolved.URL != "" {
			h.deliverImage(w, r, selected)
			return
		}
	}
	h.serveGeneratedPoster(w, r, collection.Title, true)
}

// serveTaggedCollage serves the collage a viewer's tag names and reports
// whether the tag named one. A tag minted for a viewer this collage belongs to
// gets that viewer's collage, else the generated poster, and a failed read is an
// upstream error; any other tag is left to the caller.
func (h *ImagesHandler) serveTaggedCollage(w http.ResponseWriter, r *http.Request, collection *models.LibraryCollection, collectionID, routeID, tag string) bool {
	key, ok := verifiedCollageImageTag(h.imageTags, routeID, tag)
	if !ok {
		return false
	}
	poster, found, err := h.collectionCollage(r.Context(), collectionID, key)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return true
	}
	if found {
		if selected := h.resolveCollectionImage(r, poster.Path, compatImagePrimary, imageSelection{matched: true}); selected.resolved.URL != "" {
			h.deliverImage(w, r, selected)
			return true
		}
	}
	h.serveGeneratedPoster(w, r, collection.Title, true)
	return true
}

// resolveCollectionImage resolves a collection's stored image into selection.
// Where the route reads the store, the image is the narrowest stored rendition
// at least compatRungTolerance of the target width, with the original kept to
// answer when the rendition is missing: an image restored from a backup may hold
// only its original. Elsewhere the client is redirected without a store read,
// and the original is the image. With no size parameters the target is the
// width a list shows, the small poster rung or the medium backdrop rung. Other
// references (absolute, app-relative, or an original with no renditions) resolve
// as they are.
func (h *ImagesHandler) resolveCollectionImage(r *http.Request, ref, imageType string, selection imageSelection) imageSelection {
	ref = strings.TrimSpace(ref)
	original := h.resolveCollectionArtwork(r.Context(), ref)
	selection.resolved = original
	renditions := artworkkey.CollectionRenditions(ref)
	if len(renditions) == 0 || original.URL == "" || !h.streams(r) {
		return selection
	}
	ladder, size := artworkkey.ImagePoster, imagesize.Small
	if imageType == compatBackdropImageType {
		ladder, size = artworkkey.ImageBackdrop, imagesize.Medium
	}
	var target int
	if box := compatRequestBox(r); box != (compatImageBox{}) {
		target = compatTargetWidth(box, compatImageAspect(ladder))
	} else {
		target, _ = imagesize.VariantWidthPx(imagesize.Variant(ladder, size))
	}
	chosen := ref
	// The renditions run widest first, so the last one that is wide enough is
	// the narrowest.
	for _, name := range renditions {
		width, ok := imagesize.VariantWidthPx(name)
		if !ok || float64(width) < compatRungTolerance*float64(target) {
			break
		}
		chosen = artworkkey.Variant(ref, name)
	}
	if chosen == ref {
		return selection
	}
	if rung := h.resolveCollectionArtwork(r.Context(), chosen); rung.URL != "" {
		selection.resolved, selection.original = rung, original
	}
	return selection
}

func (h *ImagesHandler) collectionCollage(ctx context.Context, collectionID, key string) (catalog.CollectionPoster, bool, error) {
	if h.collectionPosters == nil {
		return catalog.CollectionPoster{}, false, nil
	}
	return h.collectionPosters.CollectionCollage(ctx, collectionID, key)
}

// requestSession returns the request's compat session, if any.
func (h *ImagesHandler) requestSession(r *http.Request) *Session {
	session := SessionFromContext(r.Context())
	if session == nil && h.sessions != nil {
		if token, ok := ExtractToken(r); ok {
			session, _ = h.sessions.GetContext(r.Context(), token)
		}
	}
	return session
}

// collectionVisibleToSession reports whether the session may see the
// collection. A missing session resolves to not-visible (anonymous image GETs
// without a valid tag get a clean 404).
func (h *ImagesHandler) collectionVisibleToSession(ctx context.Context, session *Session, collection *models.LibraryCollection) (bool, error) {
	if session == nil {
		return false, nil
	}
	visible, err := visibleLibraryIDSet(ctx, h.content, session)
	if err != nil {
		return false, err
	}
	if !collectionVisible(collection, visible) {
		return false, nil
	}
	if h.collections == nil {
		return true, nil
	}
	// As the BoxSet listing and detail decide: a collection whose members the
	// viewer can open none of is not served, so neither is its artwork or the
	// poster generated from its title.
	access := catalog.AccessFilter{}
	if h.accessFilter != nil {
		access = h.accessFilter(ctx, session.StreamAppUserID, session.ProfileID)
	}
	collections := []*models.LibraryCollection{collection}
	counts, err := h.collections.ViewerCollectionCounts(ctx, collections, withCompatAccessExclusions(access))
	if err != nil {
		slog.WarnContext(ctx, "counting compat collection for the viewer failed", "component", "jellycompat", "error", err)
	}
	return len(catalog.CollectionsShownToViewer(collections, counts)) == 1, nil
}

// serveCollectionsViewImage serves the synthetic Collections library tile. It is
// always a generated "Collections" poster, authorized by the signed tag or any
// authenticated session.
func (h *ImagesHandler) serveCollectionsViewImage(w http.ResponseWriter, r *http.Request, imageType, tag string) {
	if imageType != compatImagePrimary {
		writeError(w, http.StatusNotFound, "NotFound", "Image not found")
		return
	}
	seed := imageTagSeed(collectionsViewID, compatImagePrimary, compatCardImageSize, generatedPosterSeed(collectionsViewCaption), "", time.Time{})
	authorized := tag != "" && h.imageTags != nil && h.imageTags.Equal(seed, tag)
	if !authorized {
		if h.requestSession(r) == nil {
			writeError(w, http.StatusNotFound, "NotFound", "Image not found")
			return
		}
	}
	h.serveGeneratedPoster(w, r, collectionsViewCaption, false)
}

// serveGeneratedPoster renders (or reuses) a gradient poster captioned with text
// and writes it as a PNG. A poster drawn from a collection's title can change
// with the title, so it carries a content ETag and is revalidated on every use.
// The Collections tile never changes and keeps its day-long public header.
func (h *ImagesHandler) serveGeneratedPoster(w http.ResponseWriter, r *http.Request, caption string, revalidate bool) {
	pngBytes, err := generatedCollectionPoster(caption)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "InternalError", "Failed to render image")
		return
	}
	if revalidate {
		serveRevalidatedBytes(w, r, "poster.png", "image/png", pngBytes)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.WriteHeader(http.StatusOK)
	// The bytes are a PNG this server drew, sent as image/png, never as markup.
	_, _ = w.Write(pngBytes) //nolint:gosec // G705: see above
}

// serveRevalidatedBytes answers with bytes a client keeps but revalidates on
// every use: the ETag is a prefix of the content's SHA-256, so an unchanged
// body answers 304.
func serveRevalidatedBytes(w http.ResponseWriter, r *http.Request, name, contentType string, data []byte) {
	sum := sha256.Sum256(data)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:8])+`"`)
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
}
