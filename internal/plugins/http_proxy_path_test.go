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
		{"decoded parent traversal", ContentPrefix + "/plugins/1/public/../admin"},
		{"double encoded traversal", ContentPrefix + "/plugins/1/public/%252e%252e/admin"},
		{"dot segment", ContentPrefix + "/plugins/1/public/./ok"},
		{"encoded slash", ContentPrefix + "/plugins/1/public/a%2fb"},
		{"encoded slash in mount id", ContentPrefix + "/plugins/1%2fpublic/ok"},
		{"encoded backslash", ContentPrefix + "/plugins/1/public/a%5cb"},
		{"encoded nul byte", ContentPrefix + "/plugins/1/public/a%00b"},
		{"empty interior segment", ContentPrefix + "/plugins/1/public//ok"},
		{"leading double slash", ContentPrefix + "/plugins/1//public/ok"},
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
		{"interior double slash on asset mount", ContentPrefix + "/plugin-assets/1/public//ok.txt"},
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
		{"encoded traversal", "public/%2e%2e/admin/secret.txt"},
		{"backslash", `public\..\admin\secret.txt`},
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
