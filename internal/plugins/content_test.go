package plugins

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

type contentTestService struct {
	request  *pluginv1.HandleHTTPRequest
	access   string
	file     string
	response *pluginv1.HandleHTTPResponse
}

func (s *contentTestService) RouteDescriptors(context.Context, int) ([]*pluginv1.HttpRouteDescriptor, error) {
	return []*pluginv1.HttpRouteDescriptor{
		{Method: "POST", Path: "/page", Access: s.access},
		{Method: "GET", Path: "/asset.txt", Access: s.access, StaticAsset: true},
		{Method: "*", Path: "/assets/*", Access: s.access},
	}, nil
}
func (s *contentTestService) ResolveAssetPath(context.Context, int, string) (string, error) {
	return s.file, nil
}
func (s *contentTestService) HTTPRoutesClient(context.Context, int, string) (httpRouteClient, error) {
	return s, nil
}
func (s *contentTestService) Handle(_ context.Context, r *pluginv1.HandleHTTPRequest) (*pluginv1.HandleHTTPResponse, error) {
	s.request = r
	if s.response != nil {
		return s.response, nil
	}
	return &pluginv1.HandleHTTPResponse{StatusCode: 299, Body: []byte("<html>opaque</html>"), Headers: map[string]string{"Content-Type": "text/html", "Location": "/api/v1/plugins/1/absolute", "Set-Cookie": "must-not-forward"}}, nil
}

func TestContentHandlerProxyAndAccess(t *testing.T) {
	service := &contentTestService{}
	theme := &profileCapturingThemeLookup{}
	proxy := NewHTTPProxy(service, profileTestInstallationStore{}).WithUserThemeLookup(theme)
	for _, tc := range []struct {
		policy string
		access ContentAccess
		status int
	}{
		{"public", ContentAccess{}, 299},
		{"authenticated", ContentAccess{}, 401},
		{"authenticated", ContentAccess{Authenticated: true, UserID: 7, ProfileID: "launch-profile"}, 299},
		{"admin", ContentAccess{Authenticated: true}, 403},
		{"admin", ContentAccess{Authenticated: true, Admin: true}, 299},
	} {
		service.access = tc.policy
		service.request = nil
		h := NewContentHandler(proxy, func(*http.Request) ContentAccess { return tc.access }, nil)
		req := httptest.NewRequest(http.MethodPost, ContentPrefix+"/plugins/1/page?repeat=a&repeat=b", strings.NewReader("opaque body"))
		req.Header.Set("Authorization", "Bearer synthetic")
		req.Header.Set("Cookie", "synthetic=secret")
		req.Header.Set("Content-Type", "text/plain")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Fatalf("%s: %d %s", tc.policy, rec.Code, rec.Body)
		}
		if tc.status != 299 {
			if service.request != nil {
				t.Fatal("unauthorized dispatch")
			}
			continue
		}
		got := service.request
		if got.Path != "/page" || got.Method != "POST" || string(got.Body) != "opaque body" || got.Query == nil || got.Query.Fields["repeat"].GetStringValue() != "a" {
			t.Fatal(got)
		}
		if got.Headers["Authorization"] != "" || got.Headers["Cookie"] != "" || got.Headers["Content-Type"] != "text/plain" {
			t.Fatal(got.Headers)
		}
		if rec.Body.String() != "<html>opaque</html>" || rec.Header().Get("Location") != "/api/v1/plugins/1/absolute" || rec.Header().Get("Set-Cookie") != "" {
			t.Fatal(rec.Header(), rec.Body)
		}
		if tc.access.UserID > 0 && theme.profileID != "launch-profile" {
			t.Fatal("launch profile lost")
		}
	}
}

// TestContentHandlerRefusesOffOriginRedirects: a plugin redirect relayed on
// the v2 mount stays on the origin the request arrived on; one that leaves
// it, a scheme downgrade included, is a 502.
func TestContentHandlerRefusesOffOriginRedirects(t *testing.T) {
	service := &contentTestService{access: "authenticated"}
	handler := NewContentHandler(NewHTTPProxy(service, profileTestInstallationStore{}), func(*http.Request) ContentAccess { return ContentAccess{Authenticated: true} }, nil)
	for _, tc := range []struct {
		name     string
		status   int32
		location string
		want     int
	}{
		{"relative", http.StatusSeeOther, ContentPrefix + "/plugins/1/done", http.StatusSeeOther},
		{"absolute same origin", http.StatusFound, "https://Silo.Test:443/elsewhere", http.StatusFound},
		{"another host", http.StatusFound, "https://elsewhere.example/x", http.StatusBadGateway},
		{"scheme relative", http.StatusTemporaryRedirect, "//elsewhere.example/x", http.StatusBadGateway},
		{"downgrade", http.StatusPermanentRedirect, "http://silo.test/x", http.StatusBadGateway},
		{"backslash", http.StatusFound, `/\elsewhere.example/x`, http.StatusBadGateway},
		{"control character", http.StatusFound, "/\t/elsewhere.example/x", http.StatusBadGateway},
		{"three slashes", http.StatusTemporaryRedirect, "///elsewhere.example/x", http.StatusBadGateway},
		{"four slashes", http.StatusFound, "////elsewhere.example/x", http.StatusBadGateway},
		{"scheme and three slashes", http.StatusFound, "https:///elsewhere.example/x", http.StatusBadGateway},
		{"leading space before slashes", http.StatusFound, " ///elsewhere.example/x", http.StatusBadGateway},
		{"newline", http.StatusFound, "/\n/elsewhere.example/x", http.StatusBadGateway},
		{"not a redirect", http.StatusCreated, "https://elsewhere.example/x", http.StatusCreated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service.response = &pluginv1.HandleHTTPResponse{StatusCode: tc.status, Headers: map[string]string{"location": tc.location}}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "https://silo.test"+ContentPrefix+"/plugins/1/page", nil))
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
			wantLocation := tc.location
			if tc.want == http.StatusBadGateway {
				wantLocation = ""
			}
			if got := rec.Header().Get("Location"); got != wantLocation {
				t.Fatalf("Location = %q, want %q", got, wantLocation)
			}
		})
	}

	// Two spellings of Location: the guard must not check one and send the
	// other, so the redirect is refused whichever one the map yields first.
	service.response = &pluginv1.HandleHTTPResponse{StatusCode: http.StatusFound, Headers: map[string]string{
		"Location": ContentPrefix + "/plugins/1/done",
		"location": "https://elsewhere.example/x",
	}}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "https://silo.test"+ContentPrefix+"/plugins/1/page", nil))
	if rec.Code != http.StatusBadGateway || rec.Header().Get("Location") != "" {
		t.Fatalf("two Location spellings: status = %d, Location = %q; want 502 and none", rec.Code, rec.Header().Get("Location"))
	}
}

// TestContentHandlerResolvesEveryRequest: the content handler asks its access
// resolver for every page and asset request before the proxy runs, so the
// resolver's answer for a session another app's key opened (no session)
// holds on every plugin-content route. Catches a path through the handler
// that dispatches without asking.
func TestContentHandlerResolvesEveryRequest(t *testing.T) {
	service := &contentTestService{access: "public", file: t.TempDir() + "/asset.txt"}
	proxy := NewHTTPProxy(service, profileTestInstallationStore{})
	routes, assets := 0, 0
	h := NewContentHandler(proxy,
		func(*http.Request) ContentAccess { routes++; return ContentAccess{} },
		func(*http.Request) ContentAccess { assets++; return ContentAccess{} })
	for _, tc := range []struct {
		method, path string
		counter      *int
	}{
		{http.MethodPost, ContentPrefix + "/plugins/1/page", &routes},
		{http.MethodGet, ContentPrefix + "/plugins/1/", &routes},
		{http.MethodGet, ContentPrefix + "/plugin-assets/1/asset.txt", &assets},
	} {
		before := *tc.counter
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(tc.method, tc.path, nil))
		if *tc.counter != before+1 {
			t.Errorf("%s %s dispatched without resolving access", tc.method, tc.path)
		}
	}
}

// A plugin can use a strong validator for the bytes it returns to Silo.
// Only full web asset reads can share a weak validator across encodings.
func TestPluginWebAssetValidators(t *testing.T) {
	const strong, weak = `"build"`, `W/"build"`
	for _, tc := range []struct {
		name, method, file, media string
		status                    int32
		cache, byteRange, wantTag string
	}{
		{"module", "GET", "app.wasm", "application/wasm", 200, "", "", weak},
		{"script metadata", "HEAD", "bundle.mjs", "text/javascript; charset=utf-8", 200, "", "", weak},
		{"stylesheet", "GET", "site.css", "text/css", 200, "", "", weak},
		{"mutable data", "GET", "settings.js", "application/json", 200, "", "", strong},
		{"nonasset route", "GET", "settings", "text/javascript", 200, "", "", strong},
		{"write", "PUT", "app.wasm", "application/wasm", 200, "", "", strong},
		{"partial", "GET", "app.wasm", "application/wasm", 206, "", "", strong},
		{"ignored range", "GET", "app.wasm", "application/wasm", 200, "", "bytes=0-9", strong},
		{"no transform", "GET", "app.wasm", "application/wasm", 200, "private, No-Transform", "", strong},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, ContentPrefix+"/plugins/1/assets/"+tc.file, nil)
			if tc.byteRange != "" {
				r.Header.Set("Range", tc.byteRange)
			}
			service := &contentTestService{access: "public"}
			handler := NewContentHandler(NewHTTPProxy(service, profileTestInstallationStore{}), nil, nil)
			service.response = &pluginv1.HandleHTTPResponse{
				StatusCode: tc.status, Headers: map[string]string{
					"ETag": strong, "Content-Type": tc.media, "Cache-Control": tc.cache,
				},
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, r)
			h := rec.Result().Header
			if h.Get("ETag") != tc.wantTag {
				t.Errorf("ETag = %q, want %q", h.Get("ETag"), tc.wantTag)
			}
			if tc.method != "GET" || tc.status != http.StatusOK || tc.byteRange != "" {
				return
			}
			// A 304 can omit the type. The suffix alone must not turn a
			// previously strong JSON validator into a weak asset validator.
			r.Header.Set("If-None-Match", h.Get("ETag"))
			rec = httptest.NewRecorder()
			service.response = &pluginv1.HandleHTTPResponse{
				StatusCode: http.StatusNotModified, Headers: map[string]string{"ETag": strong, "Cache-Control": tc.cache},
			}
			handler.ServeHTTP(rec, r)
			if got := service.request.Headers["If-None-Match"]; got != tc.wantTag {
				t.Errorf("forwarded If-None-Match = %q, want %q", got, tc.wantTag)
			}
			h = rec.Result().Header
			if h.Get("ETag") != tc.wantTag || (h.Get("Vary") == "Accept-Encoding") != (tc.wantTag == weak) {
				t.Errorf("304 ETag = %q, Vary = %q", h.Get("ETag"), h.Values("Vary"))
			}
		})
	}
}
