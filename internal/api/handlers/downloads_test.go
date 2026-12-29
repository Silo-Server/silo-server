package handlers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodepool/nodepooltest"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/downloads"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	policyengine "github.com/Silo-Server/silo-server/internal/policy"
	"github.com/Silo-Server/silo-server/internal/streamtelemetry"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// fakeDownloadService answers the calls that serve a file. Any other service
// call panics on the nil embedded interface.
type fakeDownloadService struct {
	DownloadService
	directBody      string
	directErr       error
	gotDirectFileID int
	gotServeID      string
}

func (f *fakeDownloadService) ServeDirect(_ context.Context, w http.ResponseWriter, _ *http.Request, _, fileID int, _ string, _ catalog.AccessFilter) error {
	f.gotDirectFileID = fileID
	if f.directBody != "" {
		_, _ = w.Write([]byte(f.directBody))
	}
	if f.directErr != nil {
		return f.directErr
	}
	_, _ = w.Write([]byte("served"))
	return nil
}

func (f *fakeDownloadService) ServeFile(_ context.Context, w http.ResponseWriter, _ *http.Request, _ int, _, _, downloadID string, _ catalog.AccessFilter) error {
	f.gotServeID = downloadID
	_, _ = w.Write([]byte("served"))
	return nil
}

type proxyDownloadService struct {
	*fakeDownloadService
	directTarget  *downloads.FileTarget
	managedTarget *downloads.FileTarget
}

func (s *proxyDownloadService) ResolveDirectFile(context.Context, int, int, string, catalog.AccessFilter) (*downloads.FileTarget, error) {
	return s.directTarget, nil
}

func (s *proxyDownloadService) ResolveManagedFile(context.Context, int, string, string, string, catalog.AccessFilter) (*downloads.FileTarget, error) {
	return s.managedTarget, nil
}

// downloadTestRequest builds a request with auth claims and optional profile +
// device identity (as the viewer-access middleware / client headers would set).
func downloadTestRequest(method, target string, body []byte, userID int, profileID, deviceID string) *http.Request {
	var r *http.Request
	if body != nil {
		r = httptest.NewRequest(method, target, bytes.NewReader(body))
	} else {
		r = httptest.NewRequest(method, target, nil)
	}
	if userID != 0 {
		ctx := apimw.SetClaims(r.Context(), &auth.Claims{
			UserID:    userID,
			Role:      "user",
			TokenType: auth.TokenTypeAccess,
		})
		if profileID != "" {
			ctx = apimw.SetProfileID(ctx, profileID)
		}
		r = r.WithContext(ctx)
	}
	if deviceID != "" {
		r.Header.Set("X-Silo-Device-Id", deviceID)
	}
	return r
}

// A transfer that fails after the file's headers and first bytes went out
// aborts the response instead of appending a JSON 500, and logs only when the
// failure is the server's: a client that left has canceled the request.
func TestHandleDirectDownloadAbortsAfterResponseCommitted(t *testing.T) {
	routes := map[string]func(*DownloadHandler, http.ResponseWriter, *http.Request){
		"direct": (*DownloadHandler).HandleDirectDownload,
		"proxy":  (*DownloadHandler).HandleDirectDownloadViaProxy,
	}
	for name, handle := range routes {
		for _, clientLeft := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/client_left=%v", name, clientLeft), func(t *testing.T) {
				var logs bytes.Buffer
				previous := slog.Default()
				slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
				t.Cleanup(func() { slog.SetDefault(previous) })

				svc := &fakeDownloadService{
					directBody: "partial",
					directErr:  fmt.Errorf("serving download: %w", downloads.ErrResponseCommitted),
				}
				req := downloadTestRequest(http.MethodGet, "/direct-download?file_id=42", nil, 7, "", "")
				if clientLeft {
					ctx, cancel := context.WithCancel(req.Context())
					cancel()
					req = req.WithContext(ctx)
				}
				rec := httptest.NewRecorder()
				func() {
					defer func() {
						if got := recover(); got != http.ErrAbortHandler { //nolint:errorlint // sentinel compared by identity, as net/http does
							t.Fatalf("panic = %v, want http.ErrAbortHandler", got)
						}
					}()
					handle(NewDownloadHandler(svc), rec, req)
				}()

				if rec.Body.String() != "partial" {
					t.Fatalf("body = %q, want the partial file only", rec.Body.String())
				}
				logged := strings.Contains(logs.String(), "direct download failed after the response started")
				if logged == clientLeft || strings.Contains(logs.String(), "level=ERROR") {
					t.Fatalf("client left = %v, logs = %q", clientLeft, logs.String())
				}
			})
		}
	}
}

func TestHandleDirectDownloadViaProxyRedirectsToProxy(t *testing.T) {
	const secret = "download-proxy-secret"
	maxJobs := 1
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer proxy.Close()
	svc := &proxyDownloadService{
		fakeDownloadService: &fakeDownloadService{},
		directTarget:        &downloads.FileTarget{Path: "/media/movie.mkv", MediaFileID: 42, ProxyEligible: true},
	}
	proxies := nodepool.NewProxyPool()
	proxies.SetNodes([]*nodepool.Node{{ID: 5, URL: proxy.URL + "/", Enabled: true, Healthy: true, MaxJobs: &maxJobs}})
	planner := nodepool.NewPlanner(proxies, nodepooltest.NewTranscodePool())
	h := NewDownloadHandler(svc)
	h.SetProxyDelivery(planner, func() string { return secret })
	rec := httptest.NewRecorder()
	h.HandleDirectDownloadViaProxy(rec, downloadTestRequest(http.MethodHead, "/direct-download-proxy?file_id=42", nil, 7, "", ""))

	if rec.Code != http.StatusTemporaryRedirect {
		t.Fatalf("status = %d, want 307 (body: %s)", rec.Code, rec.Body.String())
	}
	location := rec.Header().Get("Location")
	claims, err := streamtoken.Verify(strings.TrimPrefix(location, proxy.URL+"/downloads/file/"), secret)
	if err != nil {
		t.Fatal(err)
	}
	// The token is bound to the proxy it redirects to, so no other proxy serves it.
	if claims.MediaPath != "/media/movie.mkv" || claims.MediaFileID != 42 || claims.ProxyNodeID != 5 {
		t.Fatalf("claims = %+v", claims)
	}
	if svc.gotDirectFileID != 0 {
		t.Fatalf("local ServeDirect called for file %d", svc.gotDirectFileID)
	}
	// HEAD never becomes an active proxy transfer, so it must return the only
	// available slot immediately rather than waiting for reservation expiry.
	if plan := planner.PlanDownload("after-head"); plan.ProxyNode == nil {
		t.Fatal("HEAD request retained the proxy's only job slot")
	}
	planner.ReleaseSession("after-head")

	// The proxy records the download it serves. Recording the redirect too
	// would show an administrator two downloads for one.
	cfg := streamtelemetry.DefaultConfig("redirect-test")
	cfg.Enabled = true
	registry := streamtelemetry.NewRegistry(cfg, streamtelemetry.NewLocalStore(), nil)
	route := streamtelemetry.MediaRoute{Family: streamtelemetry.FamilyNative, Method: http.MethodGet, Pattern: "/direct-download-proxy", Class: streamtelemetry.ClassTransfer, Role: streamtelemetry.RoleViewerEgress, Enrolled: true}
	rec = httptest.NewRecorder()
	registry.Observe(route)(http.HandlerFunc(h.HandleDirectDownloadViaProxy)).ServeHTTP(rec,
		downloadTestRequest(http.MethodGet, "/direct-download-proxy?file_id=42", nil, 7, "", ""))
	if transfers := registry.Sweep().Transfers; rec.Code != http.StatusTemporaryRedirect || len(transfers) != 0 {
		t.Fatalf("redirect = %d, recorded transfers = %+v, want 307 and none", rec.Code, transfers)
	}

	// A connected app must still present a live session for each transfer,
	// even when a healthy proxy is eligible to serve the very same file.
	req := downloadTestRequest(http.MethodGet, "/direct-download-proxy?file_id=42", nil, 7, "profile", "silo-app-key")
	login := apimw.GetClaims(req.Context())
	login.SessionID, login.SessionKind = "app-login", auth.SessionKindGrantedApp
	rec = httptest.NewRecorder()
	h.HandleDirectDownloadViaProxy(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Location") != "" || svc.gotDirectFileID != 42 {
		t.Fatalf("grant direct delivery: %d, file %d", rec.Code, svc.gotDirectFileID)
	}
	svc.managedTarget = svc.directTarget
	rec = httptest.NewRecorder()
	if err := h.ServeDownloadFile(rec, req, "download", true); err != nil || rec.Code != http.StatusOK || rec.Header().Get("Location") != "" || svc.gotServeID != "download" {
		t.Fatalf("grant managed delivery: %d, download %q, err %v", rec.Code, svc.gotServeID, err)
	}
}

func TestHandleDirectDownloadFallsBackWhenProxyCannotServePath(t *testing.T) {
	proxy := httptest.NewServer(http.NotFoundHandler())
	defer proxy.Close()
	svc := &proxyDownloadService{
		fakeDownloadService: &fakeDownloadService{},
		directTarget:        &downloads.FileTarget{Path: "/media/movie.mkv", MediaFileID: 42, ProxyEligible: true},
	}
	proxies := nodepool.NewProxyPool()
	proxies.SetNodes([]*nodepool.Node{{URL: proxy.URL, Enabled: true, Healthy: true}})
	h := NewDownloadHandler(svc)
	h.SetProxyDelivery(nodepool.NewPlanner(proxies, nodepooltest.NewTranscodePool()), func() string { return "secret" })
	rec := httptest.NewRecorder()
	h.HandleDirectDownloadViaProxy(rec, downloadTestRequest(http.MethodGet, "/direct-download-proxy?file_id=42", nil, 7, "", ""))

	if rec.Code != http.StatusOK || svc.gotDirectFileID != 42 {
		t.Fatalf("status = %d file = %d body = %s", rec.Code, svc.gotDirectFileID, rec.Body.String())
	}
}

// ceilingOverrideDecider stands in for a custom action override that keeps
// every download grant but narrows the download quality ceiling to 1080p.
type ceilingOverrideDecider struct{}

func (ceilingOverrideDecider) CheckAction(context.Context, policyengine.ActionInput) (policyengine.ActionDecision, policyengine.Meta, error) {
	return policyengine.ActionDecision{Allowed: true, QualityCeiling: "1080p"}, policyengine.Meta{}, nil
}

type singleFileRepo struct {
	downloads.FileResolver
	file *models.MediaFile
}

func (r singleFileRepo) GetByID(context.Context, int) (*models.MediaFile, error) { return r.file, nil }

type singleUserRepo struct{ user *models.User }

func (r singleUserRepo) GetByID(context.Context, int) (*models.User, error) { return r.user, nil }

type openItemAccess struct{}

func (openItemAccess) EnsureAccessible(context.Context, string, catalog.AccessFilter) error {
	return nil
}

func (openItemAccess) EnsureAccessibleIDs(_ context.Context, ids []string, _ catalog.AccessFilter) (map[string]bool, error) {
	allowed := make(map[string]bool, len(ids))
	for _, id := range ids {
		allowed[id] = true
	}
	return allowed, nil
}

type countingLinkIssuer struct{ calls int }

func (i *countingLinkIssuer) GenerateDirectDownloadLinkToken(int, string, string, string, *int, int) (string, time.Time, error) {
	i.calls++
	return "link-token", time.Now().Add(time.Minute), nil
}

// overrideCeilingDownloadService is the real download service over one
// on-disk file of the given resolution, with a 1080p override ceiling.
func overrideCeilingDownloadService(t *testing.T, resolution string) *downloads.Service {
	t.Helper()
	path := filepath.Join(t.TempDir(), "movie-"+resolution+".mkv")
	if err := os.WriteFile(path, []byte("original bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	allowed := true
	cfg := config.DownloadConfig{Enabled: true}
	svc := downloads.NewService(nil, nil, nil,
		singleFileRepo{file: &models.MediaFile{ID: 42, ContentID: "movie", FilePath: path, Resolution: resolution}},
		nil, nil, singleUserRepo{user: &models.User{ID: 7, DownloadAllowed: &allowed}}, openItemAccess{}, nil, &cfg)
	svc.SetActionDecider(ceilingOverrideDecider{})
	return svc
}

// TestDirectDownloadRefusesOriginalAboveOverrideCeiling is the #2234
// regression: every direct-download entry point (GET and HEAD, the
// proxy-aware variant, and link minting) refuses a 2160p original under a
// 1080p override ceiling with the policy denial, and serves nothing.
func TestDirectDownloadRefusesOriginalAboveOverrideCeiling(t *testing.T) {
	svc := overrideCeilingDownloadService(t, "2160p")
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		t.Run("direct_"+method, func(t *testing.T) {
			rec := httptest.NewRecorder()
			NewDownloadHandler(svc).HandleDirectDownload(rec, downloadTestRequest(method, "/direct-download?file_id=42", nil, 7, "", ""))
			if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "original bytes") {
				t.Fatalf("status = %d body = %q, want 403 without file bytes", rec.Code, rec.Body.String())
			}
		})
		t.Run("proxy_"+method, func(t *testing.T) {
			proxyRequests := 0
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				proxyRequests++
				w.WriteHeader(http.StatusOK)
			}))
			defer proxy.Close()
			proxies := nodepool.NewProxyPool()
			proxies.SetNodes([]*nodepool.Node{{URL: proxy.URL, Enabled: true, Healthy: true}})
			h := NewDownloadHandler(svc)
			h.SetProxyDelivery(nodepool.NewPlanner(proxies, nodepooltest.NewTranscodePool()), func() string { return "secret" })
			rec := httptest.NewRecorder()
			h.HandleDirectDownloadViaProxy(rec, downloadTestRequest(method, "/direct-download-proxy?file_id=42", nil, 7, "", ""))
			if rec.Code != http.StatusForbidden || rec.Header().Get("Location") != "" || proxyRequests != 0 {
				t.Fatalf("status = %d location = %q proxy requests = %d, want 403 with no redirect", rec.Code, rec.Header().Get("Location"), proxyRequests)
			}
		})
	}
	t.Run("link", func(t *testing.T) {
		issuer := &countingLinkIssuer{}
		h := NewDownloadHandler(svc)
		h.SetDirectDownloadLinks(issuer)
		ctx := apimw.SetProfileID(apimw.SetClaims(context.Background(), &auth.Claims{
			UserID: 7, Role: "user", SessionID: "s1", TokenType: auth.TokenTypeAccess,
		}), "p1")
		if _, _, err := h.CreateDirectDownloadLink(ctx, 42); !errors.Is(err, downloads.ErrDownloadNotAllowed) || issuer.calls != 0 {
			t.Fatalf("CreateDirectDownloadLink() error = %v, issuer calls = %d; want ErrDownloadNotAllowed and no link", err, issuer.calls)
		}
	})

	// The same override leaves a file at the ceiling downloadable.
	rec := httptest.NewRecorder()
	NewDownloadHandler(overrideCeilingDownloadService(t, "1080p")).HandleDirectDownload(rec, downloadTestRequest(http.MethodGet, "/direct-download?file_id=42", nil, 7, "", ""))
	if rec.Code != http.StatusOK || rec.Body.String() != "original bytes" {
		t.Fatalf("1080p original: status = %d body = %q, want 200 with the file", rec.Code, rec.Body.String())
	}
}
