package jellycompat

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/artworkserve"
	"github.com/Silo-Server/silo-server/internal/blobstore"
)

// compatStoredImageBudget is how long a Jellyfin image request waits for the
// artwork store to answer a HEAD or to start a read. It is the 30 seconds the
// image proxy gave a metadata provider, so a store that stops answering ties up
// one request for that long, not for as long as the client waits. The native
// artwork route has no such limit.
const compatStoredImageBudget = 30 * time.Second

// streams reports whether the route answers r with stored bytes: where the
// server streams stored artwork, and for a client that cannot follow a redirect.
func (h *ImagesHandler) streams(r *http.Request) bool {
	return h.artworkStore != nil && (h.streamStored || shouldProxyCompatImageRequest(r))
}

// deliverStored answers a request for a stored image from the artwork store. A
// HEAD asks whether the object exists and never reads it. When the selection
// names an original to fall back on and the chosen rendition is not stored, the
// original answers instead, and its answer is never kept as long as the exact
// image's would be.
func (h *ImagesHandler) deliverStored(w http.ResponseWriter, r *http.Request, selected imageSelection) {
	if r.Method == http.MethodHead {
		h.headStored(w, r, selected)
		return
	}
	errs := artworkserve.Errors{
		NotFound: func(w http.ResponseWriter, _ *http.Request) {
			writeError(w, http.StatusNotFound, "NotFound", "Image not found")
		},
		Unavailable: func(w http.ResponseWriter, _ *http.Request) {
			writeError(w, http.StatusServiceUnavailable, "ServiceUnavailable", "Image unavailable")
		},
	}
	if original := selected.original; original.Key != "" {
		errs.NotFound = func(w http.ResponseWriter, r *http.Request) {
			h.deliverStored(w, r, imageSelection{resolved: original, sessionDecided: selected.sessionDecided})
		}
	}
	store := budgetStore{Store: h.artworkStore, budget: compatStoredImageBudget}
	artworkserve.Serve(w, r, store, h.artworkRepair, selected.resolved.Key, func() string {
		if !selected.exact() {
			return "private, no-cache"
		}
		cacheControl := artworkkey.ResponseCacheControl(selected.resolved.Key, selected.resolved.LinkExpiresAt, h.clock())
		if rest, ok := strings.CutPrefix(cacheControl, "public"); ok && selected.sessionDecided {
			cacheControl = "private" + rest
		}
		return cacheControl
	}, errs)
}

// headStored answers a HEAD of a stored image: 200 when the object exists, 404
// when it does not and 503 when the store fails or does not answer within the
// budget. The chosen rendition and its fallback share one budget.
func (h *ImagesHandler) headStored(w http.ResponseWriter, r *http.Request, selected imageSelection) {
	ctx, cancel := context.WithTimeout(r.Context(), compatStoredImageBudget)
	defer cancel()
	_, err := h.artworkStore.Stat(ctx, selected.resolved.Key)
	if errors.Is(err, blobstore.ErrNotFound) && selected.original.Key != "" {
		_, err = h.artworkStore.Stat(ctx, selected.original.Key)
	}
	switch {
	case err == nil:
		setCompatImageRouteNoStore(w.Header())
		w.WriteHeader(http.StatusOK)
	case errors.Is(err, blobstore.ErrNotFound):
		writeError(w, http.StatusNotFound, "NotFound", "Image not found")
	default:
		writeError(w, http.StatusServiceUnavailable, "ServiceUnavailable", "Image unavailable")
	}
}

// budgetStore gives each read of the store a budget for its first byte. A Get
// the store has not answered by then fails with context.DeadlineExceeded. The
// budget ends when Get returns: the body streams for as long as the client
// reads it.
type budgetStore struct {
	blobstore.Store
	budget time.Duration
}

func (s budgetStore) Get(ctx context.Context, key string) (io.ReadCloser, blobstore.ObjectInfo, error) {
	// The reader is bound to its Get's context, so the context can only end when
	// the reader is closed, or when the budget runs out first.
	ctx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(s.budget, cancel)
	reader, info, err := s.Store.Get(ctx, key)
	if !timer.Stop() {
		cancel()
		if reader != nil {
			_ = reader.Close()
		}
		return nil, blobstore.ObjectInfo{}, fmt.Errorf("reading %q: no answer within %v: %w", key, s.budget, context.DeadlineExceeded)
	}
	if err != nil {
		cancel()
		return nil, info, err
	}
	closer := cancelOnClose{ReadCloser: reader, cancel: cancel}
	if seeker, ok := reader.(io.Seeker); ok {
		return seekableCancelOnClose{cancelOnClose: closer, Seeker: seeker}, info, nil
	}
	return closer, info, nil
}

// cancelOnClose releases a read's context when the reader closes.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c cancelOnClose) Close() error {
	defer c.cancel()
	return c.ReadCloser.Close()
}

// seekableCancelOnClose keeps the seeking of a local file, which Serve uses to
// jump to a range instead of reading up to it.
type seekableCancelOnClose struct {
	cancelOnClose
	io.Seeker
}
