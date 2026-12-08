package jellycompat

import (
	"context"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/models"
)

// stalledStoreLimit bounds how long a stalled store waits for a caller that
// never gives up, so a route without a budget fails an assertion instead of
// deadlocking the test's clock.
const stalledStoreLimit = 10 * time.Minute

// stalledImageStore never answers a Stat or Get until its context ends, as a
// storage backend that accepts the connection and sends nothing.
type stalledImageStore struct{ *fakeImageStore }

func stall(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(stalledStoreLimit):
		return context.DeadlineExceeded
	}
}

func (s stalledImageStore) Get(ctx context.Context, _ string) (io.ReadCloser, blobstore.ObjectInfo, error) {
	return nil, blobstore.ObjectInfo{}, stall(ctx)
}

func (s stalledImageStore) Stat(ctx context.Context, _ string) (blobstore.ObjectInfo, error) {
	return blobstore.ObjectInfo{}, stall(ctx)
}

// slowBodyStore answers a Get at once with a body whose first byte takes
// bodyDelay and which ends with the Get's context, as an object store stream does.
type slowBodyStore struct {
	*fakeImageStore
	bodyDelay time.Duration
}

func (s slowBodyStore) Get(ctx context.Context, key string) (io.ReadCloser, blobstore.ObjectInfo, error) {
	reader, info, err := s.fakeImageStore.Get(ctx, key)
	if err != nil {
		return nil, info, err
	}
	return &slowBody{done: ctx.Done(), err: ctx.Err, delay: s.bodyDelay, ReadCloser: reader}, info, nil
}

type slowBody struct {
	io.ReadCloser
	done   <-chan struct{}
	err    func() error
	delay  time.Duration
	waited bool
}

func (b *slowBody) Read(p []byte) (int, error) {
	if !b.waited {
		b.waited = true
		select {
		case <-b.done:
			return 0, b.err()
		case <-time.After(b.delay):
		}
	}
	return b.ReadCloser.Read(p)
}

// A Jellyfin image read from storage answers 503 once the store has been silent
// for the 30 seconds main's image proxy allowed a provider, before any byte of
// the response is written. The test runs on the synctest clock, so it measures
// the budget without waiting for it.
func TestImageRouteStoredReadBudget(t *testing.T) {
	poster := catalogKey("poster", "original", "a")
	movie := &models.MediaItem{ContentID: "movie-1", Type: "movie", PosterPath: poster}

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		t.Run("a stalled store on "+method, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newRouteFixture(true)
				f.h.artworkStore = stalledImageStore{f.store}
				routeID := f.withItem(movie)
				start := time.Now()
				rec := f.do(routeRequest{method: method, routeID: routeID, imageType: "Primary"})
				if rec.Code != http.StatusServiceUnavailable {
					t.Errorf("status = %d, want 503; body = %q", rec.Code, rec.Body.String())
				}
				if waited := time.Since(start); waited != 30*time.Second {
					t.Errorf("answered after %v, want 30s", waited)
				}
			})
		})
	}

	t.Run("a body that starts after the budget is still served", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newRouteFixture(true)
			f.h.artworkStore = slowBodyStore{fakeImageStore: f.store, bodyDelay: 45 * time.Second}
			routeID := f.withItem(movie)
			rec := f.do(routeRequest{routeID: routeID, imageType: "Primary"})
			if rec.Code != http.StatusOK || rec.Body.String() != poster {
				t.Errorf("status = %d, body = %q, want 200 serving %s", rec.Code, rec.Body.String(), poster)
			}
		})
	})
}

// lateMissingStore answers a Get of each key in late with not-found after
// delay, and stalls on any other key, as a slow store that holds a BoxSet's
// original but not its rendition.
type lateMissingStore struct {
	*fakeImageStore
	late  map[string]bool
	delay time.Duration
}

func (s lateMissingStore) Get(ctx context.Context, key string) (io.ReadCloser, blobstore.ObjectInfo, error) {
	if !s.late[key] {
		return nil, blobstore.ObjectInfo{}, stall(ctx)
	}
	select {
	case <-ctx.Done():
		return nil, blobstore.ObjectInfo{}, ctx.Err()
	case <-time.After(s.delay):
		return nil, blobstore.ObjectInfo{}, blobstore.ErrNotFound
	}
}

// A BoxSet whose rendition is missing falls back to its original within the
// same 30 seconds: the original's read does not get a budget of its own.
func TestImageRouteFallbackSharesTheBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, original, routeID, tag := boxSetRoute(true)
		f.h.artworkStore = lateMissingStore{
			fakeImageStore: f.store,
			late:           map[string]bool{artworkkey.Variant(original, "w300"): true},
			delay:          29 * time.Second,
		}
		start := time.Now()
		rec := f.do(routeRequest{routeID: routeID, imageType: "Primary", query: tagQuery(tag)})
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503; body = %q", rec.Code, rec.Body.String())
		}
		if waited := time.Since(start); waited != 30*time.Second {
			t.Errorf("answered after %v, want 30s", waited)
		}
	})
}
