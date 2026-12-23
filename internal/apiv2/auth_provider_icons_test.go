package apiv2

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/pluginhost"
	"github.com/Silo-Server/silo-server/internal/plugins"
)

type iconAssetService struct{ file string }

func (iconAssetService) RouteDescriptors(context.Context, int) ([]*pluginv1.HttpRouteDescriptor, error) {
	return []*pluginv1.HttpRouteDescriptor{{Method: http.MethodGet, Path: "/assets/*", Access: "public", StaticAsset: true}}, nil
}

func (s iconAssetService) ResolveAssetPath(context.Context, int, string) (string, error) {
	return s.file, nil
}

func (iconAssetService) HTTPRoutesClient(context.Context, int, string) (*pluginhost.HTTPRoutesClient, error) {
	return nil, errors.New("static assets need no plugin client")
}

// An advertised login icon must be a URL the plugin-content proxy serves; the
// proxy refuses escaped dots that the icon check decodes away.
func TestAuthProviderIconIsServedByPluginContent(t *testing.T) {
	file := filepath.Join(t.TempDir(), "icon.svg")
	if err := os.WriteFile(file, []byte("<svg/>"), 0o600); err != nil {
		t.Fatal(err)
	}
	proxy := plugins.NewHTTPProxyWithTypedResolver(iconAssetService{file: file}, nil)
	content := plugins.NewContentHandler(proxy, nil, nil)
	reg := &Registry{deps: Dependencies{AuthProviderIconPublic: proxy.PublicGETRoute, PluginContent: content}}

	for _, iconURL := range []string{
		plugins.ContentPrefix + "/plugins/3/assets/icon.svg",
		plugins.ContentPrefix + "/plugins/3/assets/icon%2Esvg",
		legacyPluginAssets + "3/assets/icon%2Esvg",
	} {
		got := reg.authProviderIcon(t.Context(), auth.LoginProviderInfo{InstallationID: 3, IconURL: iconURL})
		if got == "" {
			t.Fatalf("authProviderIcon(%q) dropped the icon", iconURL)
		}
		rec := httptest.NewRecorder()
		content.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, got, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("authProviderIcon(%q) = %q, which the proxy answers %d", iconURL, got, rec.Code)
		}
	}
}
