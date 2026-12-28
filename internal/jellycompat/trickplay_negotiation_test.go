package jellycompat

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/trickplay"
)

func negotiatedTrickplayRouter(handler *PlaybackHandler) http.Handler {
	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r = r.WithContext(context.WithValue(r.Context(), compatSessionKey, &Session{Token: "token-1"}))
			next.ServeHTTP(w, r)
		})
	})
	router.Get(compatTrickplaySheetRoute, handler.HandleTrickplaySheet)
	router.Get(compatTrickplayPlaylistRoute, handler.HandleTrickplayPlaylist)
	return router
}

type versionedTrickplaySheets struct{}

func (versionedTrickplaySheets) OpenSheet(_ context.Context, fileID, _, index int, opts trickplay.SheetOpenOptions) (trickplay.OpenedSheet, bool, error) {
	return openedFakeSheet(strconv.Itoa(fileID), fmt.Sprintf(`"%d-%d"`, fileID, index), opts), true, nil
}

func TestTrickplaySheetRevalidatesAfterVersionSwitch(t *testing.T) {
	handler, _ := newTwoVersionPlaybackInfoHandler(t)
	handler.Trickplay = versionedTrickplaySheets{}
	now := time.Now()
	store := NewPlaybackSessionStore(time.Hour, func() time.Time { return now })
	handler.playbackStore = store
	router := negotiatedTrickplayRouter(handler)
	itemID := handler.codec.EncodeStringID(EncodedIDItem, "movie-1")
	path := "/Videos/" + itemID + "/Trickplay/300/0.jpg"
	etag := ""
	for _, fileID := range []int{42, 43} {
		now = now.Add(time.Minute)
		store.PutNegotiated(PlaybackSession{
			ID: fmt.Sprint(fileID), CompatToken: "token-1", ItemID: "movie-1", UpstreamMediaFileID: fileID,
		})
		rec := getWithToken(router, path, "If-None-Match", etag)
		if rec.Code != http.StatusOK || rec.Body.String() != fmt.Sprint(fileID) {
			t.Fatalf("selected file %d: status=%d body=%s", fileID, rec.Code, rec.Body.String())
		}
		if cache := rec.Header().Get("Cache-Control"); cache != "private, no-cache" {
			t.Fatalf("selected file %d permits stale sheet reuse: %s", fileID, cache)
		}
		if next := rec.Header().Get("ETag"); next == "" || next == etag {
			t.Fatalf("selected file %d did not change the validator: %s", fileID, next)
		} else {
			etag = next
		}
	}
	rec := getWithToken(router, path, "If-None-Match", etag)
	if rec.Code != http.StatusNotModified || rec.Body.Len() != 0 || rec.Header().Get("Cache-Control") != "private, no-cache" {
		t.Fatalf("unchanged source revalidation: status=%d body=%s headers=%v", rec.Code, rec.Body.String(), rec.Header())
	}
}
