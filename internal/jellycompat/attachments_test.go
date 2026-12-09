package jellycompat

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/go-chi/chi/v5"
)

//nolint:misspell // ASS uses the literal Dialogue record type.
func TestAttachmentServesActualFontAndRejectsWrongRoute(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is required for attachment extraction")
	}
	fontPath := filepath.Join("..", "..", "web", "public", "vendor", "pdfjs", "standard_fonts", "LiberationSans-Regular.ttf")
	font, err := os.ReadFile(fontPath)
	if err != nil {
		t.Fatal(err)
	}
	secondFontPath := filepath.Join(filepath.Dir(fontPath), "LiberationSans-Bold.ttf")
	secondFont, err := os.ReadFile(secondFontPath)
	if err != nil {
		t.Fatal(err)
	}
	mediaPath := filepath.Join(t.TempDir(), "attached.mkv")
	assPath := filepath.Join(filepath.Dir(mediaPath), "movie.ass")
	if err := os.WriteFile(assPath, []byte("[Script Info]\nScriptType: v4.00+\n[V4+ Styles]\nFormat: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding\nStyle: Default,Liberation Sans,20,&H00FFFFFF,&H000000FF,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,1,0,2,10,10,10,1\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: 0,0:00:00.00,0:00:00.10,Default,,0,0,0,,Hello\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), ffmpeg, "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "color=size=16x16:duration=0.1", "-i", assPath, "-map", "0:v", "-map", "1:s", "-c:s", "ass", "-c:v", "ffv1", "-attach", fontPath, "-attach", secondFontPath, "-metadata:s:t", "mimetype=application/x-truetype-font", "-metadata:s:t:1", "filename=payload.html", mediaPath)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, output)
	}
	bundle, err := playback.ExtractAttachedSubtitleFonts(t.Context(), mediaPath, ffmpeg, 0, nil)
	if err != nil || len(bundle) != 2 || !bytes.Equal(bundle[0].Data, font) || !bytes.Equal(bundle[1].Data, secondFont) || bundle[0].StreamIndex != 2 || bundle[1].StreamIndex != 3 {
		t.Fatalf("real bundle framing: %d fonts, %v", len(bundle), err)
	}
	// Negotiate the fixture through the public handler, then follow its discovered URL.
	codec := NewResourceIDCodec()
	itemID := codec.EncodeStringID(EncodedIDItem, "movie-1")
	version := catalog.FileVersion{FileID: 42, FilePath: mediaPath, Container: "mkv", SubtitleTracks: []catalog.VersionSubtitleTrack{{Index: 1, Codec: "ass"}}}
	discovery := &PlaybackHandler{codec: codec, deviceProfiles: NewDeviceProfileStore(time.Hour, nil), playbackStore: NewPlaybackSessionStore(time.Hour, nil), fileResolver: testCompatFileResolver{file: &models.MediaFile{ID: 42, FilePath: mediaPath}}, FFmpegPath: ffmpeg, content: &stubContentService{detail: &upstreamItemDetail{ContentID: "movie-1", Versions: []catalog.FileVersion{version}}}}
	sessions := NewSessionStore(time.Hour, nil)
	if err := sessions.Put(Session{Token: "discovery-token", StreamAppUserID: 1}); err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	router.With(PlaybackSessionAuth(sessions, discovery.playbackStore, nil, nil)).Post("/Items/{id}/PlaybackInfo", discovery.HandlePlaybackInfo)
	router.With(PlaybackSessionAuth(sessions, discovery.playbackStore, nil, nil)).Get("/Videos/{id}/{routeMediaSourceId}/Attachments/{routeIndex}", discovery.HandleAttachment)
	request := httptest.NewRequest("POST", "/Items/"+itemID+"/PlaybackInfo", strings.NewReader(`{}`))
	request.Header.Set("X-Emby-Token", "discovery-token")
	negotiated := httptest.NewRecorder()
	router.ServeHTTP(negotiated, request)
	if negotiated.Code != 200 {
		t.Fatalf("negotiation %d: %s", negotiated.Code, negotiated.Body.String())
	}
	var response playbackInfoResponseDTO
	if err := json.Unmarshal(negotiated.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.MediaSources) != 1 || len(response.MediaSources[0].MediaAttachments) != 2 {
		t.Fatalf("missing attachment: %s", negotiated.Body.String())
	}
	attachment := response.MediaSources[0].MediaAttachments[0]
	if attachment["Index"] != float64(2) || attachment["FileName"] != "LiberationSans-Regular.ttf" || attachment["Codec"] != "ttf" {
		t.Fatalf("metadata: %+v", attachment)
	}
	delivered := httptest.NewRecorder()
	router.ServeHTTP(delivered, httptest.NewRequest("GET", attachment["DeliveryUrl"].(string), nil))
	if delivered.Code != 200 || !bytes.Equal(delivered.Body.Bytes(), font) {
		t.Fatalf("discovered font: %d %d bytes", delivered.Code, delivered.Body.Len())
	}
	if cc := delivered.Header().Get("Cache-Control"); cc != "private, max-age=2592000, immutable" {
		t.Fatalf("attachment Cache-Control = %q, want private, max-age=2592000, immutable", cc)
	}
	attachmentETag := delivered.Header().Get("ETag")
	if attachmentETag == "" || !strings.HasPrefix(attachmentETag, `W/"`) {
		t.Fatalf("attachment ETag = %q, want weak content-hash ETag", attachmentETag)
	}
	if got := delivered.Header().Values("Vary"); len(got) != 0 {
		t.Fatalf("attachment 200 GET Vary = %q, want empty (set by compression middleware)", got)
	}
	rangeReq := httptest.NewRequest("GET", attachment["DeliveryUrl"].(string), nil)
	rangeReq.Header.Set("Range", "bytes=0-15")
	ranged := httptest.NewRecorder()
	router.ServeHTTP(ranged, rangeReq)
	if ranged.Code != 206 || len(ranged.Header().Values("Vary")) != 0 {
		t.Fatalf("attachment 206 = %d Vary=%q, want 206 with no Vary", ranged.Code, ranged.Header().Values("Vary"))
	}
	revalReq := httptest.NewRequest("GET", attachment["DeliveryUrl"].(string), nil)
	revalReq.Header.Set("If-None-Match", attachmentETag)
	reval := httptest.NewRecorder()
	router.ServeHTTP(reval, revalReq)
	if reval.Code != 304 || reval.Body.Len() != 0 {
		t.Fatalf("attachment If-None-Match = %d len=%d, want 304 empty", reval.Code, reval.Body.Len())
	}
	if reval.Header().Get("ETag") != attachmentETag || reval.Header().Get("Cache-Control") != "private, max-age=2592000, immutable" || reval.Header().Get("Vary") != "Accept-Encoding" {
		t.Fatalf("attachment 304 headers: ETag=%q Cache-Control=%q Vary=%q", reval.Header().Get("ETag"), reval.Header().Get("Cache-Control"), reval.Header().Values("Vary"))
	}
	second := response.MediaSources[0].MediaAttachments[1]
	delivered = httptest.NewRecorder()
	router.ServeHTTP(delivered, httptest.NewRequest("GET", second["DeliveryUrl"].(string), nil))
	if second["Index"] != float64(3) || second["FileName"] != "attachment-1.ttf" || second["MimeType"] != "font/ttf" || delivered.Code != 200 || !bytes.Equal(delivered.Body.Bytes(), secondFont) || delivered.Header().Get("Content-Type") != "font/ttf" || delivered.Header().Get("X-Content-Type-Options") != "nosniff" || strings.Contains(delivered.Header().Get("Content-Disposition"), "payload.html") {
		t.Fatalf("second discovered font: %d %d bytes", delivered.Code, delivered.Body.Len())
	}

	source := PlaybackMediaSource{ID: "source-42", FileID: 42}
	store := NewPlaybackSessionStore(time.Hour, nil)
	store.Put(PlaybackSession{ID: "play-1", CompatToken: "token-1", RouteItemID: "item-1", ItemID: "movie-1", MediaSources: []PlaybackMediaSource{source}})
	h := &PlaybackHandler{playbackStore: store, fileResolver: testCompatFileResolver{file: &models.MediaFile{ID: 42, FilePath: mediaPath}}, FFmpegPath: ffmpeg, content: &stubContentService{detail: &upstreamItemDetail{ContentID: "movie-1", Versions: []catalog.FileVersion{{FileID: 42}}}}}
	for _, tc := range []struct {
		item, source, index string
		status              int
	}{{"item-1", "source-42", "2", 200}, {"wrong-item", "source-42", "2", 404}, {"item-1", "wrong-source", "2", 404}, {"item-1", "source-42", "0", 404}} {
		route := chi.NewRouteContext()
		route.URLParams.Add("id", tc.item)
		route.URLParams.Add("routeMediaSourceId", tc.source)
		route.URLParams.Add("routeIndex", tc.index)
		r := httptest.NewRequest("GET", "/attachment?PlaySessionId=play-1", nil)
		ctx := context.WithValue(t.Context(), chi.RouteCtxKey, route)
		ctx = context.WithValue(ctx, compatSessionKey, &Session{Token: "token-1"})
		rr := httptest.NewRecorder()
		h.HandleAttachment(rr, r.WithContext(ctx))
		if rr.Code != tc.status || (tc.status == 200 && !bytes.Equal(rr.Body.Bytes(), font)) {
			t.Fatalf("%+v: status=%d bytes=%d", tc, rr.Code, rr.Body.Len())
		}
	}
}

func TestAttachmentWaitIsCanceledWhenExtractionSlotsAreFull(t *testing.T) {
	for range cap(compatAttachmentSlots) {
		compatAttachmentSlots <- struct{}{}
	}
	defer func() {
		for range cap(compatAttachmentSlots) {
			<-compatAttachmentSlots
		}
	}()
	store := NewPlaybackSessionStore(time.Hour, nil)
	store.Put(PlaybackSession{ID: "ps", CompatToken: "token", RouteItemID: "item", ItemID: "movie", MediaSources: []PlaybackMediaSource{{ID: "source", FileID: 42}}})
	h := &PlaybackHandler{playbackStore: store, fileResolver: testCompatFileResolver{file: &models.MediaFile{ID: 42, FilePath: "must-not-open"}}, content: &stubContentService{detail: &upstreamItemDetail{Versions: []catalog.FileVersion{{FileID: 42}}}}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	route := chi.NewRouteContext()
	route.URLParams.Add("id", "item")
	route.URLParams.Add("routeMediaSourceId", "source")
	route.URLParams.Add("routeIndex", "1")
	ctx = context.WithValue(ctx, chi.RouteCtxKey, route)
	ctx = context.WithValue(ctx, compatSessionKey, &Session{Token: "token"})
	rr := httptest.NewRecorder()
	h.HandleAttachment(rr, httptest.NewRequest("GET", "/attachment?PlaySessionId=ps", nil).WithContext(ctx))
	if rr.Code != 503 || !strings.Contains(rr.Body.String(), "busy") {
		t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
	}
	if len(compatAttachmentSlots) != cap(compatAttachmentSlots) {
		t.Fatal("waiting request consumed an occupied extraction slot")
	}
}
