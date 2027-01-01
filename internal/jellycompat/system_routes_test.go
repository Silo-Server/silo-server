package jellycompat

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
)

// Jellyfin serves Ping on GET and POST and answers with the product name as a
// JSON string; Branding/Css (and Css.css) answers 200 with empty text/css.
func TestRouterServesPingAndBrandingCSSLikeJellyfin(t *testing.T) {
	cfg, err := config.LoadFromDB(map[string]string{})
	if err != nil {
		t.Fatalf("LoadFromDB: %v", err)
	}
	router := NewRouter(Dependencies{Config: cfg})

	for _, tc := range []struct {
		method, path, contentType, body string
	}{
		{http.MethodGet, "/System/Ping", "application/json", "\"Jellyfin Server\"\n"},
		{http.MethodPost, "/System/Ping", "application/json", "\"Jellyfin Server\"\n"},
		// The recorder keeps a HEAD body; net/http's server drops it.
		{http.MethodHead, "/System/Ping", "application/json", "\"Jellyfin Server\"\n"},
		{http.MethodGet, "/Branding/Css", "text/css; charset=utf-8", ""},
		{http.MethodGet, "/Branding/Css.css", "text/css; charset=utf-8", ""},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			if got := rec.Header().Get("Content-Type"); got != tc.contentType {
				t.Errorf("Content-Type = %q, want %q", got, tc.contentType)
			}
			if got := rec.Body.String(); got != tc.body {
				t.Errorf("body = %q, want %q", got, tc.body)
			}
		})
	}
}

// Native /api/v2 probes aimed at the Jellyfin compatibility listener must not
// return Go's plain-text 404 (which Silo apps treat as a v1-only server):
// answer with an RFC 9457 problem while leaving /api/v2/artwork/* and ordinary
// unknown routes untouched.
func TestRouterIdentifiesNativeAPIV2RequestsOnCompatListener(t *testing.T) {
	cfg, err := config.LoadFromDB(map[string]string{})
	if err != nil {
		t.Fatalf("LoadFromDB: %v", err)
	}
	artworkCalled := false
	router := NewRouter(Dependencies{
		Config: cfg,
		ArtworkHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			artworkCalled = true
			w.WriteHeader(http.StatusOK)
		}),
	})

	for _, tc := range []struct {
		method, path string
	}{
		{http.MethodGet, "/api/v2/system/info"},
		{http.MethodGet, "/api/v2/system/setup"},
		{http.MethodGet, "/api/v2/system/info/"},
		{http.MethodGet, "/jellyfin/api/v2/system/info"},
		{http.MethodGet, "/emby/api/v2/system/setup"},
		{http.MethodGet, "/api/v2"},
		{http.MethodHead, "/api/v2/system/info"},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.Header.Set("X-Request-ID", "client-selected")
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404", rec.Code)
			}
			if got := rec.Header().Get("Content-Type"); got != "application/problem+json" {
				t.Errorf("Content-Type = %q, want application/problem+json", got)
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store", got)
			}
			reqID := rec.Header().Get("X-Request-ID")
			if reqID == "" || reqID == "client-selected" {
				t.Errorf("X-Request-ID = %q, want non-empty server-generated ID", reqID)
			}
			if tc.method == http.MethodHead {
				if rec.Body.Len() != 0 {
					t.Errorf("HEAD body = %q, want empty", rec.Body.String())
				}
				return
			}
			var got apiV2ProblemResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("unmarshal problem: %v (body=%q)", err, rec.Body.String())
			}
			if got.Type != nativeAPIV2WrongEndpointProblemType {
				t.Errorf("type = %q, want %q", got.Type, nativeAPIV2WrongEndpointProblemType)
			}
			if got.Status != http.StatusNotFound {
				t.Errorf("status = %d, want 404", got.Status)
			}
			if got.Title == "" || got.Detail == "" {
				t.Errorf("expected non-empty title and detail, got %+v", got)
			}
			if got.Instance != "urn:silo:request:"+reqID {
				t.Errorf("X-Request-ID=%q does not match instance=%q", reqID, got.Instance)
			}
		})
	}

	t.Run("GET /api/v2/artwork/* stays routed to artwork handler", func(t *testing.T) {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v2/artwork/sample.jpg", nil))
		if rec.Code != http.StatusOK || !artworkCalled {
			t.Fatalf("artwork route status=%d called=%v, want 200 and called", rec.Code, artworkCalled)
		}
	})

	t.Run("ordinary unknown path keeps plain 404", func(t *testing.T) {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/Unknown/Route", nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", rec.Code)
		}
		if got := rec.Body.String(); got != "404 page not found\n" {
			t.Errorf("body = %q, want plain Go 404", got)
		}
	})
}

// The Jellyfin Xbox app sends HEAD to the address a person typed, follows
// redirects, and takes the API base from the final URL by removing "/web/".
// Without the redirect it asks for "//System/Info/Public" and rejects the
// server.
func TestServerAddressHeadLeadsToAPIBase(t *testing.T) {
	cfg, err := config.LoadFromDB(map[string]string{})
	if err != nil {
		t.Fatalf("LoadFromDB: %v", err)
	}
	server := httptest.NewServer(NewRouter(Dependencies{Config: cfg}))
	defer server.Close()

	for _, address := range []string{"/", "/web"} {
		t.Run(address, func(t *testing.T) {
			head, err := server.Client().Head(server.URL + address)
			if err != nil {
				t.Fatal(err)
			}
			_ = head.Body.Close()
			base := strings.TrimSuffix(head.Request.URL.String(), "/web/")
			info, err := server.Client().Get(base + "/System/Info/Public")
			if err != nil {
				t.Fatal(err)
			}
			_ = info.Body.Close()
			if info.StatusCode != http.StatusOK {
				t.Fatalf("GET %s = %d, want 200", info.Request.URL.Path, info.StatusCode)
			}
		})
	}
}
