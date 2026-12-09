package jellycompat

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/klauspost/compress/zstd"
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

func (versionedTrickplaySheets) OpenSheet(_ context.Context, fileID, _, index int) (io.ReadCloser, string, bool, error) {
	return io.NopCloser(strings.NewReader(fmt.Sprint(fileID))), fmt.Sprintf(`"%d-%d"`, fileID, index), true, nil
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

func TestTrickplayNegotiatedSourceSurvivesAPIReplicaDB(t *testing.T) {
	pool := newCompatTestPool(t)
	handler, content := newTwoVersionPlaybackInfoHandler(t)
	for i := range content.detail.Versions {
		content.detail.Versions[i].Trickplay = new(testTrickplayGrid)
	}
	handler.playbackStore = NewDurableCompatPlaybackStore(pool, time.Hour, nil)
	sourceID := handler.codec.EncodeIntID(EncodedIDMediaSource, 43)
	resp := postPlaybackInfo(t, handler, handler.codec.EncodeStringID(EncodedIDItem, "movie-1"), `{"MediaSourceId":"`+sourceID+`"}`)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.WithoutCancel(t.Context()), `DELETE FROM jellycompat_playback_sessions WHERE id=$1`, resp.PlaySessionID)
	})
	// The replica has no native playback session and no cached negotiation.
	handler.playbackStore = NewDurableCompatPlaybackStore(pool, time.Hour, nil)
	handler.sessionMgr = nil
	sheets := &fakeTrickplaySheets{files: map[int]bool{43: true}}
	handler.Trickplay = sheets
	itemID := handler.codec.EncodeStringID(EncodedIDItem, "movie-1")
	router := negotiatedTrickplayRouter(handler)
	if rec := getWithToken(router, "/Videos/"+itemID+"/Trickplay/300/0.jpg"); rec.Code != http.StatusOK || len(sheets.opened) != 1 || sheets.opened[0] != 43 {
		t.Fatalf("replica pre-stream sheet status=%d opened=%v", rec.Code, sheets.opened)
	}
	if rec := getWithToken(router, "/Videos/"+itemID+"/Trickplay/300/tiles.m3u8"); rec.Code != http.StatusOK || strings.Count(rec.Body.String(), "MediaSourceId="+sourceID) != 3 {
		t.Fatalf("replica pre-stream playlist status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestPlayingFileUsesLatestUnambiguousNegotiation(t *testing.T) {
	now := time.Now()
	store := NewPlaybackSessionStore(time.Hour, func() time.Time { return now })
	store.PutNegotiated(PlaybackSession{ID: "playing", CompatToken: "token", ItemID: "movie-1", UpstreamSessionID: "native", UpstreamMediaFileID: 43})
	now = now.Add(time.Minute)
	store.PutNegotiated(PlaybackSession{ID: "selected", CompatToken: "token", ItemID: "movie-1", MediaSources: []PlaybackMediaSource{{FileID: 42}}})
	now = now.Add(time.Minute)
	store.PutNegotiated(PlaybackSession{ID: "unselected", CompatToken: "token", ItemID: "movie-1", MediaSources: []PlaybackMediaSource{{FileID: 43}, {FileID: 44}}})
	store.PutNegotiated(PlaybackSession{ID: "other-token", CompatToken: "another-token", ItemID: "movie-1", MediaSources: []PlaybackMediaSource{{FileID: 44}}})
	store.PutNegotiated(PlaybackSession{ID: "other-item", CompatToken: "token", ItemID: "movie-2", MediaSources: []PlaybackMediaSource{{FileID: 44}}})
	handler := &PlaybackHandler{playbackStore: store}
	if got := handler.playingFile(t.Context(), &Session{Token: "token"}, "movie-1"); got != 42 {
		t.Fatalf("latest selected file=%d want42", got)
	}
	if got := handler.playingFile(t.Context(), &Session{Token: "missing-token"}, "movie-1"); got != 0 {
		t.Fatalf("unrelated token selected file=%d", got)
	}
	if got := handler.playingFile(t.Context(), &Session{Token: "token"}, "missing-item"); got != 0 {
		t.Fatalf("unrelated item selected file=%d", got)
	}
	store = NewPlaybackSessionStore(time.Hour, func() time.Time { return now })
	store.PutNegotiated(PlaybackSession{ID: "ambiguous", CompatToken: "token", ItemID: "movie-1", MediaSources: []PlaybackMediaSource{{FileID: 43}, {FileID: 44}}})
	handler.playbackStore = store
	if got := handler.playingFile(t.Context(), &Session{Token: "token"}, "movie-1"); got != 0 {
		t.Fatalf("guessed a file from an unselected negotiation: %d", got)
	}
}

func TestTrickplayPlaylistCompressesAndRevalidatesWithWeakETag(t *testing.T) {
	handler, content := newTwoVersionPlaybackInfoHandler(t)
	for i := range content.detail.Versions {
		content.detail.Versions[i].Trickplay = new(testTrickplayGrid)
	}
	now := time.Now()
	store := NewPlaybackSessionStore(time.Hour, func() time.Time { return now })
	handler.playbackStore = store
	router := negotiatedTrickplayRouter(handler)
	itemID := handler.codec.EncodeStringID(EncodedIDItem, "movie-1")
	path := "/Videos/" + itemID + "/Trickplay/300/tiles.m3u8"

	// First request with browser Accept-Encoding: compressed zstd + weak ETag + explicit Content-Length.
	rec := getWithToken(router, path, "Accept-Encoding", "gzip, deflate, br, zstd")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/x-mpegURL" {
		t.Fatalf("Content-Type = %q, want application/x-mpegURL", got)
	}
	if got := rec.Header().Get("Content-Encoding"); got != "zstd" {
		t.Fatalf("Content-Encoding = %q, want zstd", got)
	}
	if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(rec.Body.Len()) {
		t.Fatalf("Content-Length = %q, want %d", got, rec.Body.Len())
	}
	if got := rec.Header().Get("Cache-Control"); got != "private, no-cache, no-transform" {
		t.Fatalf("Cache-Control = %q, want private, no-cache, no-transform", got)
	}
	if got := rec.Header().Values("Vary"); len(got) != 1 || got[0] != "Accept-Encoding" {
		t.Fatalf("Vary = %q, want [Accept-Encoding]", got)
	}
	etag := rec.Header().Get("ETag")
	if !strings.HasPrefix(etag, `W/"`) || !strings.HasSuffix(etag, `"`) {
		t.Fatalf("ETag = %q, want weak ETag", etag)
	}
	zr, err := zstd.NewReader(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatalf("zstd.NewReader: %v", err)
	}
	decodedZstd, err := io.ReadAll(zr)
	zr.Close()
	if err != nil || !strings.HasPrefix(string(decodedZstd), "#EXTM3U\n") || !strings.Contains(string(decodedZstd), "#EXT-X-TILES:") {
		t.Fatalf("decoded zstd playlist invalid (%v):\n%s", err, string(decodedZstd))
	}

	// Gzip-only client gets gzip with the exact same weak ETag and decoded content.
	gzRec := getWithToken(router, path, "Accept-Encoding", "gzip")
	if gzRec.Code != http.StatusOK || gzRec.Header().Get("Content-Encoding") != "gzip" || gzRec.Header().Get("ETag") != etag {
		t.Fatalf("gzip response = %d enc=%q etag=%q (want 200 gzip %q)", gzRec.Code, gzRec.Header().Get("Content-Encoding"), gzRec.Header().Get("ETag"), etag)
	}
	gr, err := gzip.NewReader(bytes.NewReader(gzRec.Body.Bytes()))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	decodedGz, err := io.ReadAll(gr)
	_ = gr.Close()
	if err != nil || !bytes.Equal(decodedGz, decodedZstd) {
		t.Fatalf("gzip decoded playlist mismatch: %v", err)
	}

	// Matching If-None-Match (weak, strong, list, or wildcard) returns 304 with no body.
	for _, inm := range []string{etag, strings.TrimPrefix(etag, "W/"), `"other", ` + etag, "*"} {
		cached := getWithToken(router, path, "Accept-Encoding", "zstd", "If-None-Match", inm)
		if cached.Code != http.StatusNotModified || cached.Body.Len() != 0 {
			t.Fatalf("If-None-Match=%q -> status=%d body=%d, want 304 empty", inm, cached.Code, cached.Body.Len())
		}
		if cached.Header().Get("ETag") != etag || cached.Header().Get("Vary") != "Accept-Encoding" || cached.Header().Get("Cache-Control") != "private, no-cache, no-transform" {
			t.Fatalf("304 headers = %v", cached.Header())
		}
	}

	// Switching active version changes the playlist and weak ETag, defeating a stale If-None-Match.
	if err := store.PutNegotiated(PlaybackSession{ID: "ps-43", CompatToken: "token-1", ItemID: "movie-1", UpstreamMediaFileID: 43}); err != nil {
		t.Fatal(err)
	}
	switched := getWithToken(router, path, "Accept-Encoding", "gzip", "If-None-Match", etag)
	if switched.Code != http.StatusOK || switched.Header().Get("ETag") == etag {
		t.Fatalf("after version switch: status=%d etag=%q (old %q)", switched.Code, switched.Header().Get("ETag"), etag)
	}
}
