package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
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
// another collection. Asking for both is a field error.
func (h *CollectionHandler) resolveAdminPoster(ctx context.Context, cmd AdminCollectionPutCommand) (adminPoster, error) {
	if cmd.PosterFrom == nil {
		prepared, err := h.prepareCollectionPoster(ctx, nil, cmd.Request.PosterSourceURL)
		if err != nil {
			return adminPoster{}, personalCollectionPosterError(ctx, "", err)
		}
		return adminPoster{prepared: prepared}, nil
	}
	if cmd.Request.PosterSourceURL != "" {
		return adminPoster{}, errPosterFromConflict()
	}
	_, admin, err := h.adminStore(ctx, cmd.PosterFrom.UserID)
	if err != nil {
		return adminPoster{}, err
	}
	source, err := admin.GetOwnedCollection(ctx, cmd.PosterFrom.CollectionID)
	if errors.Is(err, userstore.ErrCollectionNotFound) {
		return adminPoster{}, fieldError("poster_from", "The account has no such collection")
	}
	if err != nil {
		return adminPoster{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to load the poster's collection")
	}
	switch posterSourceOf(source.ID, source.PosterURL) {
	case CollectionPosterURL:
		return adminPoster{url: source.PosterURL, thumbhash: source.PosterThumbhash}, nil
	case CollectionPosterStored:
		return h.storedAdminPoster(ctx, source.PosterURL, source.PosterThumbhash)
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
		return adminPoster{}, personalCollectionPosterError(ctx, "", err)
	}
	return adminPoster{prepared: prepared}, nil
}

// errPosterFromConflict refuses poster_from sent with poster_source_url.
func errPosterFromConflict() error {
	return fieldError("poster_from", "Send poster_from or poster_source_url, not both")
}

// storedPosterObjects lists the objects of a stored poster's revision: its
// original and the sizes made from it. None when the original is gone.
func (h *CollectionHandler) storedPosterObjects(ctx context.Context, original string) ([]string, error) {
	if h.ArtworkStore == nil {
		return nil, apiError(http.StatusServiceUnavailable, "unavailable", "Collection artwork storage is unavailable")
	}
	dir := artworkkey.Directory(original)
	items, _, err := h.ArtworkStore.List(ctx, dir, "", 0)
	if err != nil {
		return nil, sourcePosterUnreadable(err)
	}
	revision := artworkkey.Revision(original)
	var keys []string
	found := false
	for _, item := range items {
		if isCollectionImageKeyIn(dir, item.Key) && artworkkey.Revision(item.Key) == revision {
			keys = append(keys, item.Key)
			found = found || item.Key == original
		}
	}
	if !found {
		return nil, nil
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
		return sourcePosterUnreadable(err)
	}
	// The collection is the source, or already shows this copy: the key
	// names the content, so there is nothing to write.
	if target == poster.original || existing.PosterURL == target {
		return nil
	}
	if err := h.putPosterObjects(ctx, dir, poster.keys); err != nil {
		return err
	}
	if err := store.UpdateCollection(ctx, userstore.UpdateCollectionInput{
		ID: collectionID, RequestProfileID: profileID, PosterURL: &target, PosterThumbhash: &poster.thumbhash,
	}); err != nil {
		return sourcePosterUnreadable(err)
	}
	cleanUpReplacedCollectionImage(ctx, h.ArtworkStore, userCollectionImagePrefix, collectionID, collectionImagePoster, existing.PosterURL, func(ctx context.Context) (string, error) {
		current, err := store.GetCollection(ctx, collectionID)
		if err != nil {
			return "", err
		}
		return current.PosterURL, nil
	})
	return nil
}

// finishAdminPoster stores the poster a committed write asked for: a copied
// or fetched image goes into the collection's own storage, and a poster the
// write replaced or cleared is removed.
func (h *CollectionHandler) finishAdminPoster(ctx context.Context, store userstore.UserStore, result userstore.CollectionByRefResult, profileID string, poster adminPoster) error {
	switch {
	case poster.copy != nil:
		return h.storeCopiedPoster(ctx, store, result.ID, profileID, poster.copy)
	case poster.prepared != nil:
		if err := h.storeCollectionPoster(ctx, store, result.ID, profileID, poster.prepared); err != nil {
			return personalCollectionPosterError(ctx, result.ID, err)
		}
	case result.PreviousPosterURL != "":
		cleanUpReplacedCollectionImage(ctx, h.ArtworkStore, userCollectionImagePrefix, result.ID, collectionImagePoster, result.PreviousPosterURL, func(ctx context.Context) (string, error) {
			current, err := store.GetCollection(ctx, result.ID)
			if err != nil {
				return "", err
			}
			return current.PosterURL, nil
		})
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
			err = sourcePosterUnreadable(err)
		}
		if len(written) > 0 {
			if _, cleanupErr := h.ArtworkStore.Delete(context.WithoutCancel(ctx), written); cleanupErr != nil {
				slog.WarnContext(ctx, "collection poster copy: removing a partial copy failed", "component", "api", "error", cleanupErr)
			}
		}
		return err
	}
	return nil
}

// readStoredPoster reads one stored poster object, bounded like an upload.
func (h *CollectionHandler) readStoredPoster(ctx context.Context, key string) ([]byte, error) {
	body, _, err := h.ArtworkStore.Get(ctx, key)
	if err != nil {
		return nil, sourcePosterUnreadable(err)
	}
	defer body.Close() //nolint:errcheck // a read-only object
	data, err := io.ReadAll(io.LimitReader(body, collectionImageMaxBytes+1))
	if err == nil && len(data) > collectionImageMaxBytes {
		err = fmt.Errorf("stored poster exceeds %d bytes", collectionImageMaxBytes)
	}
	if err != nil {
		return nil, sourcePosterUnreadable(err)
	}
	return data, nil
}

// sourcePosterUnreadable is a 500 that keeps the storage error as its cause
// and out of the message.
func sourcePosterUnreadable(cause error) error {
	return &APIError{Status: http.StatusInternalServerError, Code: codeInternalError, Message: "Failed to copy the poster", cause: cause}
}
