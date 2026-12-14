package plugins

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

type pathTestRouteClient struct {
	calls    int
	lastPath string
}

func (c *pathTestRouteClient) Handle(_ context.Context, req *pluginv1.HandleHTTPRequest) (*pluginv1.HandleHTTPResponse, error) {
	c.calls++
	c.lastPath = req.GetPath()
	return &pluginv1.HandleHTTPResponse{
		StatusCode: http.StatusOK,
		Body:       []byte(req.GetPath()),
	}, nil
}

type pathTestProxyService struct {
	descriptors   []*pluginv1.HttpRouteDescriptor
	client        *pathTestRouteClient
	assetFile     string
	assetCalls    int
	lastAssetPath string
}

func (s *pathTestProxyService) RouteDescriptors(context.Context, int) ([]*pluginv1.HttpRouteDescriptor, error) {
	return s.descriptors, nil
}

func (s *pathTestProxyService) ResolveAssetPath(_ context.Context, _ int, assetPath string) (string, error) {
	s.assetCalls++
	s.lastAssetPath = assetPath
	return s.assetFile, nil
}

func (s *pathTestProxyService) HTTPRoutesClient(context.Context, int, string) (httpRouteClient, error) {
	return s.client, nil
}

func TestHTTPProxyRejectsNonCanonicalRoutePaths(t *testing.T) {
	descriptors := []*pluginv1.HttpRouteDescriptor{
		{Method: http.MethodGet, Path: "/*", Access: "public"},
		{Method: http.MethodGet, Path: "/public/*", Access: "public"},
		{Method: http.MethodGet, Path: "/admin", Access: "admin"},
	}

	targetCases := []struct {
		name   string
		target string
	}{
		{"encoded parent traversal", ContentPrefix + "/plugins/1/public/%2e%2e/admin"},
		{"uppercase encoded parent traversal", ContentPrefix + "/plugins/1/public/%2E%2E/admin"},
		{"decoded parent traversal", ContentPrefix + "/plugins/1/public/../admin"},
		{"mixed dot encoding", ContentPrefix + "/plugins/1/public/.%2e/admin"},
		{"double encoded traversal", ContentPrefix + "/plugins/1/public/%252e%252e/admin"},
		{"dot segment", ContentPrefix + "/plugins/1/public/./ok"},
		{"encoded dot segment", ContentPrefix + "/plugins/1/public/%2e/ok"},
		{"trailing dot segment", ContentPrefix + "/plugins/1/public/."},
		{"trailing parent segment", ContentPrefix + "/plugins/1/public/.."},
		{"encoded slash", ContentPrefix + "/plugins/1/public/a%2fb"},
		{"uppercase encoded slash", ContentPrefix + "/plugins/1/public/a%2Fb"},
		{"encoded slash traversal", ContentPrefix + "/plugins/1/public/..%2fadmin"},
		{"encoded slash in mount id", ContentPrefix + "/plugins/1%2fpublic/ok"},
		{"encoded backslash", ContentPrefix + "/plugins/1/public/a%5cb"},
		{"uppercase encoded backslash", ContentPrefix + "/plugins/1/public/a%5Cb"},
		{"encoded nul byte", ContentPrefix + "/plugins/1/public/a%00b"},
		{"encoded control byte", ContentPrefix + "/plugins/1/public/a%0ab"},
		{"empty interior segment", ContentPrefix + "/plugins/1/public//ok"},
		{"leading double slash", ContentPrefix + "/plugins/1//public/ok"},
		{"bare double slash", ContentPrefix + "/plugins/1//"},
		{"non-root trailing slash", ContentPrefix + "/plugins/1/admin/"},
	}

	for _, tc := range targetCases {
		t.Run(tc.name, func(t *testing.T) {
			client := &pathTestRouteClient{}
			svc := &pathTestProxyService{descriptors: descriptors, client: client}
			handler := NewContentHandler(NewHTTPProxy(svc, profileTestInstallationStore{}), nil, nil)

			req := httptest.NewRequest(http.MethodGet, tc.target, nil)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if rec.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404 (body=%q)", rec.Code, rec.Body.String())
			}
			if client.calls != 0 {
				t.Fatalf("plugin called %d times with %q, want 0", client.calls, client.lastPath)
			}
		})
	}

	syntheticCases := []struct {
		name    string
		path    string
		rawPath string
	}{
		{"raw backslash", ContentPrefix + `/plugins/1/public\..\admin`, ""},
		{"raw nul byte", ContentPrefix + "/plugins/1/public/a\x00b", ""},
		{"mismatched raw path", ContentPrefix + "/plugins/1/public/ok", ContentPrefix + "/plugins/1/public/%2e%2e/admin"},
		{"malformed escape in raw path", ContentPrefix + "/plugins/1/public/ok", ContentPrefix + "/plugins/1/public/%ZZ"},
	}

	for _, tc := range syntheticCases {
		t.Run(tc.name, func(t *testing.T) {
			client := &pathTestRouteClient{}
			svc := &pathTestProxyService{descriptors: descriptors, client: client}
			proxy := NewHTTPProxy(svc, profileTestInstallationStore{})

			req := httptest.NewRequest(http.MethodGet, ContentPrefix+"/plugins/1/public/ok", nil)
			req.URL = &url.URL{Path: tc.path, RawPath: tc.rawPath}
			rec := httptest.NewRecorder()
			proxy.serveRoute(rec, req, 1, false, false)

			if rec.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404", rec.Code)
			}
			if client.calls != 0 {
				t.Fatalf("plugin called %d times with %q, want 0", client.calls, client.lastPath)
			}
		})
	}
}

func TestHTTPProxyAllowsCanonicalRoutePaths(t *testing.T) {
	descriptors := []*pluginv1.HttpRouteDescriptor{
		{Method: http.MethodGet, Path: "/*", Access: "public"},
		{Method: http.MethodGet, Path: "/public/*", Access: "public"},
		{Method: http.MethodGet, Path: "/admin", Access: "admin"},
	}

	cases := []struct {
		name     string
		target   string
		access   ContentAccess
		wantCode int
		wantPath string
	}{
		{"bare root", ContentPrefix + "/plugins/1/", ContentAccess{}, http.StatusOK, "/"},
		{"wildcard exact prefix", ContentPrefix + "/plugins/1/public", ContentAccess{}, http.StatusOK, "/public"},
		{"wildcard subpath", ContentPrefix + "/plugins/1/public/logo.png", ContentAccess{}, http.StatusOK, "/public/logo.png"},
		{"dots in filename and space", ContentPrefix + "/plugins/1/public/v1.2/foo..bar/my%20file.txt", ContentAccess{}, http.StatusOK, "/public/v1.2/foo..bar/my file.txt"},
		{"utf8 lowercase escape", ContentPrefix + "/plugins/1/public/caf%c3%a9.png", ContentAccess{}, http.StatusOK, "/public/café.png"},
		{"literal percent escape", ContentPrefix + "/plugins/1/public/50%25%20off.txt", ContentAccess{}, http.StatusOK, "/public/50% off.txt"},
		{"dotfile segment", ContentPrefix + "/plugins/1/.well-known/config", ContentAccess{}, http.StatusOK, "/.well-known/config"},
		{"query with dotdot", ContentPrefix + "/plugins/1/public/ok?next=../admin", ContentAccess{}, http.StatusOK, "/public/ok"},
		{"admin unauthenticated", ContentPrefix + "/plugins/1/admin", ContentAccess{}, http.StatusUnauthorized, ""},
		{"admin authorized", ContentPrefix + "/plugins/1/admin", ContentAccess{Authenticated: true, Admin: true}, http.StatusOK, "/admin"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &pathTestRouteClient{}
			svc := &pathTestProxyService{descriptors: descriptors, client: client}
			handler := NewContentHandler(NewHTTPProxy(svc, profileTestInstallationStore{}), func(*http.Request) ContentAccess {
				return tc.access
			}, nil)

			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.target, nil))
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d (body=%q)", rec.Code, tc.wantCode, rec.Body.String())
			}
			if tc.wantCode != http.StatusOK {
				if client.calls != 0 {
					t.Fatalf("plugin called %d times, want 0", client.calls)
				}
				return
			}
			if client.calls != 1 || client.lastPath != tc.wantPath {
				t.Fatalf("calls = %d, forwarded path = %q, want 1 and %q", client.calls, client.lastPath, tc.wantPath)
			}
		})
	}

	// Missing trailing slash on the plugin mount still redirects 308 to the root.
	svc := &pathTestProxyService{descriptors: descriptors, client: &pathTestRouteClient{}}
	handler := NewContentHandler(NewHTTPProxy(svc, profileTestInstallationStore{}), nil, nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, ContentPrefix+"/plugins/1", nil))
	if rec.Code != http.StatusPermanentRedirect || rec.Header().Get("Location") != ContentPrefix+"/plugins/1/" {
		t.Fatalf("mount redirect: status = %d Location = %q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestHTTPProxyServeAssetPathValidation(t *testing.T) {
	assetFile := filepath.Join(t.TempDir(), "ok.txt")
	if err := os.WriteFile(assetFile, []byte("asset-body"), 0o600); err != nil {
		t.Fatal(err)
	}
	descriptors := []*pluginv1.HttpRouteDescriptor{
		{Method: http.MethodGet, Path: "/public/*", Access: "public", StaticAsset: true},
		{Method: http.MethodGet, Path: "/admin/*", Access: "admin", StaticAsset: true},
	}

	invalidTargets := []struct {
		name   string
		target string
	}{
		{"encoded traversal on asset mount", ContentPrefix + "/plugin-assets/1/public/%2e%2e/admin/secret.txt"},
		{"decoded traversal on asset mount", ContentPrefix + "/plugin-assets/1/public/../admin/secret.txt"},
		{"dot segment on asset mount", ContentPrefix + "/plugin-assets/1/public/./ok.txt"},
		{"encoded slash on asset mount", ContentPrefix + "/plugin-assets/1/public/a%2fb.txt"},
		{"encoded backslash on asset mount", ContentPrefix + "/plugin-assets/1/public/a%5cb.txt"},
		{"encoded nul on asset mount", ContentPrefix + "/plugin-assets/1/public/a%00b.txt"},
		{"leading double slash on asset mount", ContentPrefix + "/plugin-assets/1//public/ok.txt"},
		{"interior double slash on asset mount", ContentPrefix + "/plugin-assets/1/public//ok.txt"},
		{"trailing slash on asset mount", ContentPrefix + "/plugin-assets/1/public/ok.txt/"},
		{"encoded traversal on route static asset", ContentPrefix + "/plugins/1/public/%2e%2e/admin/secret.txt"},
	}

	for _, tc := range invalidTargets {
		t.Run(tc.name, func(t *testing.T) {
			svc := &pathTestProxyService{descriptors: descriptors, assetFile: assetFile}
			handler := NewContentHandler(NewHTTPProxy(svc, profileTestInstallationStore{}), nil, nil)

			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.target, nil))
			if rec.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404", rec.Code)
			}
			if svc.assetCalls != 0 {
				t.Fatalf("ResolveAssetPath called %d times with %q, want 0", svc.assetCalls, svc.lastAssetPath)
			}
		})
	}

	directCases := []struct {
		name      string
		assetPath string
	}{
		{"parent traversal", "public/../admin/secret.txt"},
		{"encoded traversal", "public/%2e%2e/admin/secret.txt"},
		{"backslash", `public\..\admin\secret.txt`},
		{"double slash", "//public/ok.txt"},
		{"root slash", "/"},
		{"nul byte", "public/a\x00b.txt"},
	}

	for _, tc := range directCases {
		t.Run("direct "+tc.name, func(t *testing.T) {
			svc := &pathTestProxyService{descriptors: descriptors, assetFile: assetFile}
			proxy := NewHTTPProxy(svc, profileTestInstallationStore{})

			req := httptest.NewRequest(http.MethodGet, ContentPrefix+"/plugin-assets/1/public/ok.txt", nil)
			rec := httptest.NewRecorder()
			proxy.ServeAsset(rec, req, 1, tc.assetPath)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404", rec.Code)
			}
			if svc.assetCalls != 0 {
				t.Fatalf("ResolveAssetPath called %d times with %q, want 0", svc.assetCalls, svc.lastAssetPath)
			}
		})
	}

	t.Run("valid asset", func(t *testing.T) {
		svc := &pathTestProxyService{descriptors: descriptors, assetFile: assetFile}
		handler := NewContentHandler(NewHTTPProxy(svc, profileTestInstallationStore{}), nil, nil)

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, ContentPrefix+"/plugin-assets/1/public/ok.txt", nil))
		if rec.Code != http.StatusOK || rec.Body.String() != "asset-body" {
			t.Fatalf("status = %d body = %q, want 200 asset-body", rec.Code, rec.Body.String())
		}
		if svc.assetCalls != 1 || svc.lastAssetPath != "public/ok.txt" {
			t.Fatalf("assetCalls = %d lastAssetPath = %q", svc.assetCalls, svc.lastAssetPath)
		}
	})
}

func TestHTTPProxyPublicGETRouteRejectsNonCanonicalPaths(t *testing.T) {
	proxy := NewHTTPProxy(&pathTestProxyService{
		descriptors: []*pluginv1.HttpRouteDescriptor{
			{Method: http.MethodGet, Path: "/public/*", Access: "public"},
			{Method: http.MethodGet, Path: "/admin", Access: "admin"},
		},
	}, nil)

	for _, p := range []string{"/public/../admin", "/public/%2e%2e/admin", "/public//ok", `/public/a\b`, "/public/ok/"} {
		public, err := proxy.PublicGETRoute(t.Context(), 1, p)
		if err != nil || public {
			t.Fatalf("PublicGETRoute(%q) = (%v, %v), want (false, nil)", p, public, err)
		}
	}

	public, err := proxy.PublicGETRoute(t.Context(), 1, "/public/ok")
	if err != nil || !public {
		t.Fatalf("PublicGETRoute(/public/ok) = (%v, %v), want (true, nil)", public, err)
	}
}

func TestValidateCatalogManifestRejectsUncleanRoutePatterns(t *testing.T) {
	baseManifest := func(routePath string) *pluginv1.PluginManifest {
		m := testPluginManifest(t, "example.plugin", "1.0.0")
		m.HttpRoutes = []*pluginv1.HttpRouteDescriptor{
			{Method: http.MethodGet, Path: routePath, Access: "public"},
		}
		return m
	}

	for _, bad := range []string{"/callback/", "/a//b", "/x/./y", "/public/../admin", "/public/../*", "/public//*", "//*", `/public\a`} {
		if err := ValidateCatalogManifest(baseManifest(bad)); err == nil {
			t.Errorf("ValidateCatalogManifest(%q) = nil, want error", bad)
		}
	}

	for _, good := range []string{"/", "/*", "/admin", "/public/*", "/assets/icons/*"} {
		if err := ValidateCatalogManifest(baseManifest(good)); err != nil {
			t.Errorf("ValidateCatalogManifest(%q) = %v, want nil", good, err)
		}
	}
}
