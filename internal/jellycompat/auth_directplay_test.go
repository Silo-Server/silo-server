package jellycompat

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/config"
)

// addressGrantSettings sets the address-only stream grant explicitly, so no
// test depends on its default.
func addressGrantSettings(enabled bool) stubSettingsReader {
	return stubSettingsReader{values: map[string]string{config.JellyfinCompatAddressStreamGrantSettingKey: strconv.FormatBool(enabled)}}
}

// directPlayRouter wraps the probe handler in PlaybackSessionAuth and mounts it
// on a chi router so RoutePattern() and URLParam("id") are populated exactly as
// they are in production. The same handler also fronts /Items/{id}/Download to
// check that playback grants remain scoped to their negotiated item. settings
// decides the address-only grant; nil refuses it.
func directPlayRouter(t *testing.T, sessions *SessionStore, playback *PlaybackSessionStore, keyAuth *AdminAPIKeyAuthenticator, settings SettingsReader, reached *bool) *chi.Mux {
	t.Helper()
	probe := PlaybackSessionAuth(sessions, playback, keyAuth, settings)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*reached = true
		w.WriteHeader(http.StatusOK)
	}))
	r := chi.NewRouter()
	r.Handle("/Videos/{id}/stream", probe)
	r.Handle("/Videos/{id}/stream.{container}", probe)
	r.Handle("/Items/{id}/Download", probe)
	r.Handle("/Videos/{routeItemId}/{routeMediaSourceId}/Subtitles/{routeIndex}/stream.{routeFormat}", probe)
	r.Handle("/Videos/{routeItemId}/{routeMediaSourceId}/Subtitles/{routeIndex}/{routeStartPositionTicks}/stream.{routeFormat}", probe)
	return r
}

func TestPlaybackSessionAuth_ExplicitPlaybackGrant(t *testing.T) {
	for _, tc := range []struct {
		name, path, token string
		want              int
	}{
		{"item ID alone", "/Videos/item123/stream.mkv", "", http.StatusUnauthorized},
		{"source ID alone", "/Videos/item123/stream?mediaSourceId=src9", "", http.StatusUnauthorized},
		{"login token", "/Videos/item123/stream.mkv", "compat-tok", http.StatusOK},
		{"playback grant", "/Videos/item123/stream.mkv?playSessionId=ps1", "", http.StatusOK},
		{"selected source grant", "/Videos/item123/stream.mkv?PlaySessionId=ps1&MediaSourceId=src9", "", http.StatusOK},
		{"media-source route grant", "/Videos/src9/stream?static=True&PlaySessionId=ps1&MediaSourceId=src9", "", http.StatusOK},
		{"media-source route grant without query source", "/Videos/src9/stream?static=True&PlaySessionId=ps1", "", http.StatusOK},
		{"media-source route contradicting query source", "/Videos/src9/stream?static=True&PlaySessionId=ps1&MediaSourceId=other", "", http.StatusUnauthorized},
		{"foreign source", "/Videos/item123/stream.mkv?PlaySessionId=ps1&MediaSourceId=other", "", http.StatusUnauthorized},
		{"foreign item", "/Videos/other/stream.mkv?PlaySessionId=ps1", "", http.StatusUnauthorized},
		{"foreign download", "/Items/other/Download?PlaySessionId=ps1", "", http.StatusUnauthorized},
		{"own subtitle", "/Videos/item123/src9/Subtitles/2/stream.vtt?PlaySessionId=ps1", "", http.StatusOK},
		{"foreign subtitle source", "/Videos/item123/other/Subtitles/2/stream.vtt?PlaySessionId=ps1", "", http.StatusUnauthorized},
		{"invalid token cannot fall back", "/Videos/item123/stream.mkv?PlaySessionId=ps1", "invalid", http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				sessions, playback := seedDirectPlaySession(t, fixedNow)
				var reached bool
				router := directPlayRouter(t, sessions, playback, nil, nil, &reached)
				req := httptest.NewRequest(method, tc.path, nil)
				if tc.token != "" {
					req.Header.Set("X-Emby-Token", tc.token)
				}
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				if rec.Code != tc.want || reached != (tc.want == http.StatusOK) {
					t.Fatalf("%s status=%d reached=%v, want %d; %s", method, rec.Code, reached, tc.want, rec.Body.String())
				}
			}
		})
	}
}

func TestPlaybackSessionAuth_ExpiredRevokedAndTerminalGrants(t *testing.T) {
	for _, state := range []string{"expired", "revoked", "terminal"} {
		t.Run(state, func(t *testing.T) {
			now := fixedNow()
			sessions, playback := seedDirectPlaySession(t, func() time.Time { return now })
			switch state {
			case "expired":
				now = now.Add(2 * time.Hour)
			case "revoked":
				sessions.Delete("compat-tok")
			case "terminal":
				if err := playback.HideFromRouting("ps1", "compat-tok"); err != nil {
					t.Fatal(err)
				}
			}
			var reached bool
			router := directPlayRouter(t, sessions, playback, nil, nil, &reached)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/Videos/item123/stream.mkv?PlaySessionId=ps1", nil))
			if rec.Code != http.StatusUnauthorized || reached {
				t.Fatalf("status=%d reached=%v, want 401 without handler", rec.Code, reached)
			}
		})
	}
}

// seedDirectPlaySession registers a resolvable compat session plus the
// PlaybackSession that PlaybackInfo would have negotiated for the item.
func seedDirectPlaySession(t *testing.T, clock func() time.Time) (*SessionStore, *PlaybackSessionStore) {
	t.Helper()
	sessions := NewSessionStore(time.Hour, clock)
	if err := sessions.Put(Session{Token: "compat-tok", StreamAppUserID: 7}); err != nil {
		t.Fatalf("put session: %v", err)
	}
	playback := NewPlaybackSessionStore(time.Hour, clock)
	playback.Put(PlaybackSession{
		ID:           "ps1",
		CompatToken:  "compat-tok",
		RouteItemID:  "item123",
		MediaSources: []PlaybackMediaSource{{ID: "src9"}},
	})
	return sessions, playback
}

func requestWithCompatRouteItem(req *http.Request, itemID string) *http.Request {
	routeCtx := chi.NewRouteContext()
	routeCtx.URLParams.Add("id", itemID)
	return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, routeCtx))
}

// Jellyfin for Android TV and Findroid open static streams with no token and
// no PlaySessionId. While the administrator allows the address-only grant,
// only a live, recently active negotiation from the same client address and
// transport peer for the same item and source grants one.
func TestPlaybackSessionAuth_CredentialLessStaticStreamGrant(t *testing.T) {
	const grantPath = "/Videos/item123/stream?static=true&mediaSourceId=src9"
	for _, tc := range []struct {
		name, method, path string
		// peer is the transport address; forwarded is an X-Forwarded-For value.
		peer, forwarded, token string
		directNegotiation      bool
		// settings replaces the default reader, which allows the grant.
		settings SettingsReader
		mutate   func(now *time.Time, sessions *SessionStore, playback *PlaybackSessionStore)
		want     int
	}{
		{name: "negotiated source from same client", path: grantPath, want: http.StatusOK},
		{name: "setting off", path: grantPath, settings: addressGrantSettings(false), want: http.StatusUnauthorized},
		{name: "head", method: http.MethodHead, path: grantPath, want: http.StatusOK},
		{name: "container route", path: "/Videos/item123/stream.mkv?Static=true&MediaSourceId=src9", want: http.StatusOK},
		{name: "same client through trusted proxy", path: grantPath, peer: "10.0.0.1:443", forwarded: "192.0.2.1", want: http.StatusOK},
		{name: "same client through another load-balanced proxy", path: grantPath, peer: "10.0.0.2:443", forwarded: "192.0.2.1", want: http.StatusOK},
		{name: "not static", path: "/Videos/item123/stream?mediaSourceId=src9", want: http.StatusUnauthorized},
		{name: "static=1 is not the handler's static", path: "/Videos/item123/stream?static=1&mediaSourceId=src9", want: http.StatusUnauthorized},
		{name: "duplicate Static keys", path: "/Videos/item123/stream?static=true&Static=false&mediaSourceId=src9", want: http.StatusUnauthorized},
		{name: "duplicate source keys", path: "/Videos/item123/stream?static=true&mediaSourceId=src9&MediaSourceId=other", want: http.StatusUnauthorized},
		{name: "no source", path: "/Videos/item123/stream?static=true", want: http.StatusUnauthorized},
		{name: "other source", path: "/Videos/item123/stream?static=true&mediaSourceId=other", want: http.StatusUnauthorized},
		{name: "other item", path: "/Videos/other/stream?static=true&mediaSourceId=src9", want: http.StatusUnauthorized},
		{name: "media-source route alias rejected without credential", path: "/Videos/src9/stream?static=true&mediaSourceId=src9", want: http.StatusUnauthorized},
		{name: "download route", path: "/Items/item123/Download?static=true&mediaSourceId=src9", want: http.StatusUnauthorized},
		{name: "other address", path: grantPath, peer: "198.51.100.7:4000", want: http.StatusUnauthorized},
		{name: "proxied request for a directly connected negotiation", path: grantPath, peer: "10.0.0.9:5000", forwarded: "192.0.2.1", directNegotiation: true, want: http.StatusUnauthorized},
		{name: "invalid token is not rescued by a grant", path: grantPath, token: "invalid", want: http.StatusUnauthorized},
		{name: "idle negotiation", path: grantPath, mutate: func(now *time.Time, _ *SessionStore, _ *PlaybackSessionStore) {
			*now = now.Add(staticStreamGrantIdle + time.Minute)
		}, want: http.StatusUnauthorized},
		{name: "progress reports keep a long play granted", path: grantPath, mutate: func(now *time.Time, _ *SessionStore, playback *PlaybackSessionStore) {
			for range 3 {
				*now = now.Add(staticStreamGrantIdle - time.Minute)
				session, _ := playback.Get("ps1")
				session.UpdatedAt = now.Add(-staticStreamGrantTouchInterval)
				touchStaticStreamGrant(playback, session, false)
			}
		}, want: http.StatusOK},
		{name: "terminal negotiation", path: grantPath, mutate: func(_ *time.Time, _ *SessionStore, playback *PlaybackSessionStore) {
			if err := playback.HideFromRouting("ps1", "compat-tok"); err != nil {
				t.Fatal(err)
			}
		}, want: http.StatusUnauthorized},
		{name: "revoked login", path: grantPath, mutate: func(_ *time.Time, sessions *SessionStore, _ *PlaybackSessionStore) {
			sessions.Delete("compat-tok")
		}, want: http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := fixedNow()
			clock := func() time.Time { return now }
			sessions := NewSessionStore(24*time.Hour, clock)
			if err := sessions.Put(Session{Token: "compat-tok", StreamAppUserID: 7}); err != nil {
				t.Fatal(err)
			}
			playback := NewPlaybackSessionStore(24*time.Hour, clock)
			negotiatedPeer := "192.0.2.1"
			if tc.forwarded != "" && !tc.directNegotiation {
				negotiatedPeer = "10.0.0.1" // negotiated through the same proxy
			}
			playback.PutNegotiated(PlaybackSession{ID: "ps1", CompatToken: "compat-tok", ClientIP: "192.0.2.1", ClientPeer: negotiatedPeer, RouteItemID: "item123", MediaSources: []PlaybackMediaSource{{ID: "src9"}}})
			if tc.mutate != nil {
				tc.mutate(&now, sessions, playback)
			}
			_, trustedLAN, _ := net.ParseCIDR("10.0.0.0/8")
			var reached bool
			settings := tc.settings
			if settings == nil {
				settings = addressGrantSettings(true)
			}
			router := clientip.Middleware(clientip.NewResolver([]*net.IPNet{trustedLAN}))(directPlayRouter(t, sessions, playback, nil, settings, &reached))
			method := tc.method
			if method == "" {
				method = http.MethodGet
			}
			req := httptest.NewRequest(method, tc.path, nil)
			if tc.peer != "" {
				req.RemoteAddr = tc.peer
			}
			if tc.forwarded != "" {
				req.Header.Set("X-Forwarded-For", tc.forwarded)
			}
			if tc.token != "" {
				req.Header.Set("X-Emby-Token", tc.token)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != tc.want || reached != (tc.want == http.StatusOK) {
				t.Fatalf("status=%d reached=%v, want %d; %s", rec.Code, reached, tc.want, rec.Body.String())
			}
		})
	}
}

// Jellyfin serves subtitle streams anonymously, and Rivulet before 1.4.0 hands
// a sidecar URL with no credential to AVPlayer. Whatever the address-grant
// setting, a subtitle stream is granted only through a live, recently active
// negotiation of that exact item and source from the same client address and
// transport peer, and the grant does not reach video streams.
func TestPlaybackSessionAuth_CredentialLessSubtitleGrant(t *testing.T) {
	const subtitlePath = "/Videos/item123/src9/Subtitles/2/stream.srt"
	for _, tc := range []struct {
		name, method, path, peer, token string
		// forwarded is an X-Forwarded-For value, trusted from 10.0.0.0/8.
		forwarded string
		settings  SettingsReader
		mutate    func(now *time.Time, sessions *SessionStore, playback *PlaybackSessionStore)
		want      int
	}{
		{name: "negotiated source from same client", path: subtitlePath, want: http.StatusOK},
		{name: "address grant setting on changes nothing", path: subtitlePath, peer: "198.51.100.7:4000", settings: addressGrantSettings(true), want: http.StatusUnauthorized},
		{name: "proxied request for a directly connected negotiation", path: subtitlePath, peer: "10.0.0.9:5000", forwarded: "192.0.2.1", want: http.StatusUnauthorized},
		{name: "foreign PlaySessionId falls back to the address", path: subtitlePath + "?PlaySessionId=other", want: http.StatusOK},
		{name: "head is not a subtitle route method", method: http.MethodHead, path: subtitlePath, want: http.StatusUnauthorized},
		{name: "start position route", path: "/Videos/item123/src9/Subtitles/2/600000000/stream.vtt", want: http.StatusOK},
		{name: "static video stays behind the setting", path: "/Videos/item123/stream?static=true&mediaSourceId=src9", settings: addressGrantSettings(false), want: http.StatusUnauthorized},
		{name: "other source", path: "/Videos/item123/other/Subtitles/2/stream.srt", want: http.StatusUnauthorized},
		{name: "other item", path: "/Videos/other/src9/Subtitles/2/stream.srt", want: http.StatusUnauthorized},
		{name: "source id in the item position", path: "/Videos/src9/src9/Subtitles/2/stream.srt", want: http.StatusUnauthorized},
		{name: "other address", path: subtitlePath, peer: "198.51.100.7:4000", want: http.StatusUnauthorized},
		{name: "post", method: http.MethodPost, path: subtitlePath, want: http.StatusUnauthorized},
		{name: "invalid token is not rescued by a grant", path: subtitlePath, token: "invalid", want: http.StatusUnauthorized},
		{name: "idle negotiation", path: subtitlePath, mutate: func(now *time.Time, _ *SessionStore, _ *PlaybackSessionStore) {
			*now = now.Add(staticStreamGrantIdle + time.Minute)
		}, want: http.StatusUnauthorized},
		{name: "terminal negotiation", path: subtitlePath, mutate: func(_ *time.Time, _ *SessionStore, playback *PlaybackSessionStore) {
			if err := playback.HideFromRouting("ps1", "compat-tok"); err != nil {
				t.Fatal(err)
			}
		}, want: http.StatusUnauthorized},
		{name: "revoked login", path: subtitlePath, mutate: func(_ *time.Time, sessions *SessionStore, _ *PlaybackSessionStore) {
			if err := sessions.Delete("compat-tok"); err != nil {
				t.Fatal(err)
			}
		}, want: http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := fixedNow()
			clock := func() time.Time { return now }
			sessions := NewSessionStore(24*time.Hour, clock)
			if err := sessions.Put(Session{Token: "compat-tok", StreamAppUserID: 7}); err != nil {
				t.Fatal(err)
			}
			playback := NewPlaybackSessionStore(24*time.Hour, clock)
			if err := playback.PutNegotiated(PlaybackSession{ID: "ps1", CompatToken: "compat-tok", ClientIP: "192.0.2.1", ClientPeer: "192.0.2.1", RouteItemID: "item123", MediaSources: []PlaybackMediaSource{{ID: "src9"}}}); err != nil {
				t.Fatal(err)
			}
			if tc.mutate != nil {
				tc.mutate(&now, sessions, playback)
			}
			settings := tc.settings
			if settings == nil {
				settings = addressGrantSettings(false)
			}
			var reached bool
			var grantID string
			probe := PlaybackSessionAuth(sessions, playback, nil, settings)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reached = true
				if grant := playbackGrantFromContext(r.Context()); grant != nil {
					grantID = grant.ID
				}
				w.WriteHeader(http.StatusOK)
			}))
			r := chi.NewRouter()
			r.Handle("/Videos/{id}/stream", probe)
			r.Handle("/Videos/{routeItemId}/{routeMediaSourceId}/Subtitles/{routeIndex}/stream.{routeFormat}", probe)
			r.Handle("/Videos/{routeItemId}/{routeMediaSourceId}/Subtitles/{routeIndex}/{routeStartPositionTicks}/stream.{routeFormat}", probe)
			_, trustedLAN, _ := net.ParseCIDR("10.0.0.0/8")
			router := clientip.Middleware(clientip.NewResolver([]*net.IPNet{trustedLAN}))(r)
			method := tc.method
			if method == "" {
				method = http.MethodGet
			}
			req := httptest.NewRequest(method, tc.path, nil)
			if tc.peer != "" {
				req.RemoteAddr = tc.peer
			}
			if tc.forwarded != "" {
				req.Header.Set("X-Forwarded-For", tc.forwarded)
			}
			if tc.token != "" {
				req.Header.Set("X-Emby-Token", tc.token)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != tc.want || reached != (tc.want == http.StatusOK) {
				t.Fatalf("status=%d reached=%v, want %d; %s", rec.Code, reached, tc.want, rec.Body.String())
			}
			// A subtitle grant binds the handler to the play that granted it.
			if reached && strings.Contains(tc.path, "/Subtitles/") && grantID != "ps1" {
				t.Fatalf("handler grant = %q, want ps1", grantID)
			}
		})
	}
}

// TestPlaybackInfoETagGrantsItsStaticStream: the ETag PlaybackInfo hands a
// client is the per-play tag that Jellyfin for Android TV echoes as "tag" on
// its credential-less static stream.
func TestPlaybackInfoETagGrantsItsStaticStream(t *testing.T) {
	handler, routeID := newSubtitleSelectionHandler(t)
	req := httptest.NewRequest(http.MethodPost, "/Items/"+routeID+"/PlaybackInfo", strings.NewReader(`{}`))
	routeCtx := chi.NewRouteContext()
	routeCtx.URLParams.Add("id", routeID)
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, routeCtx))
	req = req.WithContext(context.WithValue(req.Context(), compatSessionKey, &Session{Token: "token-1"}))
	recorder := httptest.NewRecorder()
	handler.HandlePlaybackInfo(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var response playbackInfoResponseDTO
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if len(response.MediaSources) == 0 {
		t.Fatal("no media sources")
	}
	source := response.MediaSources[0]

	sessions := NewSessionStore(time.Hour, nil)
	if err := sessions.Put(Session{Token: "token-1", StreamAppUserID: 1}); err != nil {
		t.Fatal(err)
	}
	reached := false
	router := chi.NewRouter()
	router.With(PlaybackSessionAuth(sessions, handler.playbackStore, nil, nil)).Get("/Videos/{id}/stream", func(w http.ResponseWriter, _ *http.Request) {
		reached = true
		w.WriteHeader(http.StatusOK)
	})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/Videos/"+routeID+"/stream?container=mkv&static=true&tag="+source.ETag+"&mediaSourceId="+source.ID, nil))
	if rec.Code != http.StatusOK || !reached {
		t.Fatalf("status = %d reached = %v, want the ETag to grant the stream; %s", rec.Code, reached, rec.Body.String())
	}
}
