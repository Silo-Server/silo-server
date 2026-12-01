package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/usercollections"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// The poster of a collection an administrator reads, and the poster a write
// takes from another collection, so a replicated collection keeps its poster.

// The kinds of poster a personal collection holds, as administration reports
// them.
const (
	// CollectionPosterNone: no poster; clients show the generated collage.
	CollectionPosterNone = "none"
	// CollectionPosterStored: an image the server keeps in the collection's
	// own storage (uploaded, or fetched when the collection was made).
	CollectionPosterStored = "stored"
	// CollectionPosterURL: an image URL or bundled template poster the
	// collection points at.
	CollectionPosterURL = "url"
)

// AdminCollectionPosterFrom names the personal collection whose poster a
// write takes.
type AdminCollectionPosterFrom struct {
	UserID       int
	CollectionID string
}

// posterSourceOf classifies a collection's stored poster path the way
// personalCollectionPosterURL resolves it: a storage key outside the
// collection's own directory is no poster.
func posterSourceOf(collectionID, path string) string {
	switch {
	case path == "":
		return CollectionPosterNone
	case shareablePosterURL(path):
		return CollectionPosterURL
	case usercollections.OwnsPosterKey(collectionID, path):
		return CollectionPosterStored
	}
	return CollectionPosterNone
}

// shareablePosterURL reports whether a poster path can serve another
// collection as is: an image URL or a bundled root-relative path, not a
// storage key a collection owns and removes with itself.
func shareablePosterURL(path string) bool {
	return strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") || strings.HasPrefix(path, "/")
}

// adminPoster is the poster a write sets: an image URL set in the write
// itself, an image fetched from poster_source_url, or another collection's
// stored image copied in after the commit. None of them is no poster.
type adminPoster struct {
	url, thumbhash string
	prepared       *preparedCollectionPoster
	copy           *storedPosterCopy
}

// keepsPoster reports whether the write keeps the current poster for an
// image stored after the commit.
func (p adminPoster) keepsPoster() bool { return p.prepared != nil || p.copy != nil }

// storedPosterCopy is another collection's stored poster: the objects of its
// revision, copied byte for byte so the copy shows the same image.
type storedPosterCopy struct {
	original, thumbhash string
	keys                []string
}

// resolveAdminPoster prepares the poster a write asks for, before anything is
// written: poster_source_url fetched as on createCollection, or poster_from
// another collection. The API refuses a request that sends both.
func (h *CollectionHandler) resolveAdminPoster(ctx context.Context, cmd AdminCollectionPutCommand) (adminPoster, error) {
	if cmd.PosterFrom == nil {
		prepared, err := h.prepareCollectionPoster(ctx, nil, cmd.Request.PosterSourceURL)
		if err != nil {
			return adminPoster{}, personalCollectionPosterError(ctx, "", err)
		}
		return adminPoster{prepared: prepared}, nil
	}
	source, _, err := h.adminStore(ctx, cmd.PosterFrom.UserID)
	if err != nil {
		return adminPoster{}, err
	}
	from, err := source.GetCollection(ctx, cmd.PosterFrom.CollectionID)
	if errors.Is(err, userstore.ErrCollectionNotFound) {
		return adminPoster{}, fieldError("poster_from", "The account has no such collection")
	}
	if err != nil {
		return adminPoster{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to load the poster's collection")
	}
	switch posterSourceOf(from.ID, from.PosterURL) {
	case CollectionPosterURL:
		return adminPoster{url: from.PosterURL, thumbhash: from.PosterThumbhash}, nil
	case CollectionPosterStored:
		poster, err := h.storedAdminPoster(ctx, from.PosterURL, from.PosterThumbhash)
		if err != nil {
			return adminPoster{}, personalCollectionPosterError(ctx, from.ID, err)
		}
		return poster, nil
	}
	return adminPoster{}, nil
}

// storedAdminPoster takes another collection's stored poster. A revisioned
// one is copied byte for byte after the commit. A legacy one, named without a
// content revision, is decoded and stored anew under one, so a later poster
// from another collection can never be served at the same URL. A stored
// poster whose image is gone is no poster.
func (h *CollectionHandler) storedAdminPoster(ctx context.Context, original, thumbhash string) (adminPoster, error) {
	keys, err := h.storedPosterObjects(ctx, original)
	if err != nil || len(keys) == 0 {
		return adminPoster{}, err
	}
	if artworkkey.Revision(original) != "" {
		return adminPoster{copy: &storedPosterCopy{original: original, thumbhash: thumbhash, keys: keys}}, nil
	}
	data, err := h.readStoredPoster(ctx, original)
	if err != nil {
		return adminPoster{}, err
	}
	prepared, err := h.prepareCollectionPoster(ctx, data, "")
	if err != nil {
		return adminPoster{}, err
	}
	return adminPoster{prepared: prepared}, nil
}

// storedPosterObjects lists the objects of a stored poster's revision: its
// original and the sizes made from it. None when the original is gone.
func (h *CollectionHandler) storedPosterObjects(ctx context.Context, original string) ([]string, error) {
	if h.ArtworkStore == nil {
		return nil, apiError(http.StatusServiceUnavailable, "unavailable", "Collection artwork storage is unavailable")
	}
	keys, err := collectionImageRevisionKeys(ctx, h.ArtworkStore, artworkkey.Directory(original), artworkkey.Revision(original))
	if err != nil || !slices.Contains(keys, original) {
		return nil, err
	}
	return keys, nil
}

// storeCopiedPoster copies a stored poster's objects into collectionID's own
// poster directory and points the collection at the copy, after the write
// committed, as storeCollectionPoster does for a new image. A collection that
// already shows that poster is left alone.
func (h *CollectionHandler) storeCopiedPoster(ctx context.Context, store userstore.UserStore, collectionID, profileID string, poster *storedPosterCopy) error {
	dir := collectionImageDir(userCollectionImagePrefix, collectionID, collectionImagePoster)
	target := dir + "/" + path.Base(poster.original)
	existing, err := store.GetCollection(ctx, collectionID)
	if err != nil {
		return fmt.Errorf("loading collection: %w", err)
	}
	// The collection is the source, or already shows this copy: the key
	// names the content, so there is nothing to write.
	if target == poster.original || existing.PosterURL == target {
		return nil
	}
	if err := h.putPosterObjects(ctx, dir, poster.keys); err != nil {
		return err
	}
	return h.pointCollectionAtPoster(ctx, store, collectionID, profileID, existing.PosterURL, target, poster.thumbhash)
}

// finishAdminPoster stores the poster a committed write asked for: a copied
// or fetched image goes into the collection's own storage, and a poster the
// write replaced or cleared is removed.
func (h *CollectionHandler) finishAdminPoster(ctx context.Context, store userstore.UserStore, result userstore.CollectionByRefResult, profileID string, poster adminPoster) error {
	var err error
	switch {
	case poster.copy != nil:
		err = h.storeCopiedPoster(ctx, store, result.ID, profileID, poster.copy)
	case poster.prepared != nil:
		err = h.storeCollectionPoster(ctx, store, result.ID, profileID, poster.prepared)
	case result.PreviousPosterURL != "":
		cleanUpReplacedCollectionImage(ctx, h.ArtworkStore, userCollectionImagePrefix, result.ID, collectionImagePoster, result.PreviousPosterURL, currentPersonalPoster(store, result.ID))
	}
	if err != nil {
		return personalCollectionPosterError(ctx, result.ID, err)
	}
	return nil
}

// putPosterObjects copies keys into dir under their own names. On a failure
// it removes what it wrote: no row names those objects yet.
func (h *CollectionHandler) putPosterObjects(ctx context.Context, dir string, keys []string) error {
	written := make([]string, 0, len(keys))
	for _, key := range keys {
		data, err := h.readStoredPoster(ctx, key)
		if err == nil {
			dst := dir + "/" + path.Base(key)
			if err = h.ArtworkStore.Put(ctx, dst, data); err == nil {
				written = append(written, dst)
				continue
			}
		}
		h.removePartialPosterCopy(ctx, written)
		return err
	}
	return nil
}

// removePartialPosterCopy deletes the objects a failed copy wrote. It
// outlives a canceled request, bounded like the other artwork cleanup, and a
// failure only logs: the worst case is an orphaned revision in the
// collection's own directory, removed with the collection.
func (h *CollectionHandler) removePartialPosterCopy(ctx context.Context, written []string) {
	if len(written) == 0 {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), collectionImageCleanupTimeout)
	defer cancel()
	if _, err := h.ArtworkStore.Delete(cleanupCtx, written); err != nil {
		slog.WarnContext(ctx, "collection poster copy: removing a partial copy failed", "component", "api", "error", err)
	}
}

// readStoredPoster reads one stored poster object, bounded like an upload.
func (h *CollectionHandler) readStoredPoster(ctx context.Context, key string) ([]byte, error) {
	body, _, err := h.ArtworkStore.Get(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("reading poster %s: %w", key, err)
	}
	defer body.Close() //nolint:errcheck // a read-only object
	data, err := io.ReadAll(io.LimitReader(body, collectionImageMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("reading poster %s: %w", key, err)
	}
	if len(data) > collectionImageMaxBytes {
		return nil, fmt.Errorf("stored poster %s exceeds %d bytes", key, collectionImageMaxBytes)
	}
	return data, nil
}
