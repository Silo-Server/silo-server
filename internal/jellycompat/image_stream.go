package jellycompat

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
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
// image's would be. The rendition and its fallback share one budget.
func (h *ImagesHandler) deliverStored(w http.ResponseWriter, r *http.Request, selected imageSelection) {
	deadline := time.Now().Add(compatStoredImageBudget)
	if r.Method == http.MethodHead {
		h.headStored(w, r, selected, deadline)
		return
	}
	h.serveStored(w, r, selected, deadline)
}

// serveStored streams the selected object, or its original when the store
// does not hold it, with every read of the store bounded by deadline.
func (h *ImagesHandler) serveStored(w http.ResponseWriter, r *http.Request, selected imageSelection, deadline time.Time) {
	errs := artworkserve.Errors{
		NotFound: func(w http.ResponseWriter, _ *http.Request) {
			writeError(w, http.StatusNotFound, "NotFound", "Image not found")
		},
		Unavailable: func(w http.ResponseWriter, _ *http.Request) {
			writeError(w, http.StatusServiceUnavailable, "ServiceUnavailable", "Image unavailable")
		},
	}
	if selected.original.Key != "" {
		errs.NotFound = func(w http.ResponseWriter, r *http.Request) {
			h.serveStored(w, r, selected.fallback(), deadline)
		}
	}
	store := budgetStore{Store: h.artworkStore, deadline: deadline}
	artworkserve.Serve(w, r, store, h.artworkRepair, selected.resolved.Key, func() string {
		return h.storedCacheControl(selected)
	}, errs)
}

// storedCacheControl is the Cache-Control of a stored image's answer: the
// header its key earns when the selection is exact, with private in place of
// public when a session decided the request, and a revalidation otherwise.
func (h *ImagesHandler) storedCacheControl(selected imageSelection) string {
	if !selected.exact() {
		return "private, no-cache"
	}
	cacheControl := artworkkey.ResponseCacheControl(selected.resolved.Key, selected.resolved.LinkExpiresAt, h.clock())
	if rest, ok := strings.CutPrefix(cacheControl, "public"); ok && selected.sessionDecided {
		cacheControl = "private" + rest
	}
	return cacheControl
}

// fallback is the selection of the stored original a rendition falls back on.
// It never names the request's image, so its answer is revalidated.
func (s imageSelection) fallback() imageSelection {
	return imageSelection{resolved: s.original, sessionDecided: s.sessionDecided}
}

// headStored answers a HEAD of a stored image: 200 with the headers the GET
// sends when the object exists, 404 when it does not and 503 when the store
// fails or does not answer by deadline.
func (h *ImagesHandler) headStored(w http.ResponseWriter, r *http.Request, selected imageSelection, deadline time.Time) {
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()
	info, err := h.artworkStore.Stat(ctx, selected.resolved.Key)
	if errors.Is(err, blobstore.ErrNotFound) && selected.original.Key != "" {
		selected = selected.fallback()
		info, err = h.artworkStore.Stat(ctx, selected.resolved.Key)
	}
	switch {
	case err == nil:
		header := w.Header()
		header.Set("Content-Type", blobstore.MediaType(selected.resolved.Key))
		if info.ETag != "" {
			header.Set("ETag", info.ETag)
		}
		header.Set("Content-Length", strconv.FormatInt(info.Size, 10))
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("Content-Security-Policy", "default-src 'none'; sandbox")
		header.Set("Cache-Control", h.storedCacheControl(selected))
		w.WriteHeader(http.StatusOK)
	case errors.Is(err, blobstore.ErrNotFound):
		writeError(w, http.StatusNotFound, "NotFound", "Image not found")
	default:
		writeError(w, http.StatusServiceUnavailable, "ServiceUnavailable", "Image unavailable")
	}
}

// budgetStore bounds each read of the store by a deadline for its first byte.
// A Get the store has not answered by then fails with
// context.DeadlineExceeded. The bound ends when Get returns: the body streams
// for as long as the client reads it.
type budgetStore struct {
	blobstore.Store
	deadline time.Time
}

func (s budgetStore) Stat(ctx context.Context, key string) (blobstore.ObjectInfo, error) {
	ctx, cancel := context.WithDeadline(ctx, s.deadline)
	defer cancel()
	return s.Store.Stat(ctx, key)
}

func (s budgetStore) SupportsConditionalGet() bool {
	return blobstore.SupportsConditionalGet(s.Store)
}

func (s budgetStore) Get(ctx context.Context, key string) (io.ReadCloser, blobstore.ObjectInfo, error) {
	reader, res, err := s.GetWith(ctx, key, blobstore.GetOptions{})
	return reader, res.Info, err
}

func (s budgetStore) GetWith(ctx context.Context, key string, opts blobstore.GetOptions) (io.ReadCloser, blobstore.GetResult, error) {
	// The reader is bound to its Get's context, so the context can only end when
	// the reader is closed, or when the deadline passes first.
	ctx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(time.Until(s.deadline), cancel)
	reader, res, err := blobstore.GetWith(ctx, s.Store, key, opts)
	if !timer.Stop() {
		cancel()
		if reader != nil {
			_ = reader.Close()
		}
		return nil, blobstore.GetResult{}, fmt.Errorf("reading %q: no answer within %v: %w", key, compatStoredImageBudget, context.DeadlineExceeded)
	}
	if err != nil {
		cancel()
		return nil, res, err
	}
	closer := cancelOnClose{ReadCloser: reader, cancel: cancel}
	if seeker, ok := reader.(io.Seeker); ok {
		return seekableCancelOnClose{cancelOnClose: closer, Seeker: seeker}, res, nil
	}
	return closer, res, nil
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
