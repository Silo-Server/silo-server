package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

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
// itself, or a prepared image stored after the commit. Neither is no poster.
type adminPoster struct {
	url, thumbhash string
	prepared       *preparedCollectionPoster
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
		return adminPoster{}, fieldError("poster_from", "Send poster_from or poster_source_url, not both")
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
		// The copy gets its own stored image: the source's is removed with
		// the source, and a poster key outside a collection's directory is
		// never served.
		data, err := h.readStoredPoster(ctx, source.PosterURL)
		if err != nil {
			return adminPoster{}, err
		}
		prepared, err := h.prepareCollectionPoster(ctx, data, "")
		if err != nil {
			return adminPoster{}, personalCollectionPosterError(ctx, "", err)
		}
		return adminPoster{prepared: prepared}, nil
	}
	return adminPoster{}, nil
}

// readStoredPoster reads a stored poster's original image, bounded like an
// upload.
func (h *CollectionHandler) readStoredPoster(ctx context.Context, key string) ([]byte, error) {
	if h.ArtworkStore == nil {
		return nil, apiError(http.StatusServiceUnavailable, "unavailable", "Collection artwork storage is unavailable")
	}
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
	return &APIError{Status: http.StatusInternalServerError, Code: codeInternalError, Message: "Failed to read the source poster", cause: cause}
}
