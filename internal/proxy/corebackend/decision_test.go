package corebackend_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/nodesessions"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/proxy"
	"github.com/Silo-Server/silo-server/internal/proxy/corebackend"
	"github.com/Silo-Server/silo-server/internal/proxyauth"
	"github.com/Silo-Server/silo-server/internal/proxyauth/proxyauthtest"
)

// runtime is a proxy's configuration and its row.
type runtime struct {
	cfg *config.Config
	id  int
}

func (r runtime) Config() *config.Config            { return r.cfg }
func (r runtime) NodeRowID() (int, bool)            { return r.id, r.id > 0 }
func (r runtime) ForceReload(context.Context) error { return nil }

func newRuntime(id int) runtime {
	return runtime{cfg: &config.Config{}, id: id}
}

// wireCore is the core as a proxy reaches it: the core's
// authority, behind a JSON round trip of the frozen wire types, for the
// proxy whose key signed the call.
type wireCore struct {
	authority nodecontrol.ProxyGrantAuthority
	proxyID   int
}

func (c wireCore) AuthorizeProxyGrant(ctx context.Context, req nodecontrol.ProxyAuthorizeRequest) (*nodecontrol.ProxyAuthorizeResponse, error) {
	answer, err := c.authority.AuthorizeProxyGrant(ctx, c.proxyID, req)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(answer)
	if err != nil {
		return nil, err
	}
	var decoded nodecontrol.ProxyAuthorizeResponse
	if err := json.Unmarshal(data, &decoded); err != nil {
		return nil, err
	}
	return &decoded, nil
}

func (wireCore) SyncProxy(context.Context, nodecontrol.ProxySyncRequest) (*nodecontrol.ProxySyncResponse, error) {
	return nil, errors.New("not served")
}

func (wireCore) RelayPermit(context.Context, nodecontrol.RelayPermitRequest) (*nodecontrol.RelayPermitResponse, error) {
	return nil, errors.New("not served")
}
func (wireCore) ReportArtifactMissing(context.Context, string) error { return errors.New("not served") }
func (wireCore) LeaseDownloadBudget(context.Context, nodecontrol.DownloadBudgetRequest) (*nodecontrol.DownloadBudgetResponse, error) {
	return nil, errors.New("not served")
}

type answer struct {
	status     int
	code, body string
	retryAfter string
}

func get(t *testing.T, srv *proxy.Server, session, bearer string) answer {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/stream/v3/"+session, nil)
	req.Header.Set("Authorization", "Bearer "+bearer)
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	got := answer{status: rr.Code, retryAfter: rr.Header().Get("Retry-After")}
	if rr.Code == http.StatusOK {
		got.body = rr.Body.String()
		return got
	}
	var body struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("error body %q is not the API's error shape: %v", rr.Body.String(), err)
	}
	got.code = body.Error
	return got
}

// A proxy answers every row of the core's decision table to its viewer as
// the core decided it: status, error code and the media itself, through the
// frozen wire types and the proxy's grant cache.
func TestProxyAnswersTheCoresDecisionTable(t *testing.T) {
	media := filepath.Join(t.TempDir(), "movie.mp4")
	if err := os.WriteFile(media, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	for _, id := range proxyauthtest.DeniedIDs {
		if err := mr.Set(playback.StreamDenyKey(id), "1"); err != nil {
			t.Fatal(err)
		}
	}
	core := &proxyauth.Core{Authority: proxyauth.Authority{
		Secret: func() string { return proxyauthtest.Secret },
		Grants: proxyauthtest.NewGrants(media), Logins: proxyauthtest.Logins{}, Deny: playback.NewStreamDeny(rdb),
	}}
	srv := proxy.NewServer(newRuntime(proxyauthtest.ProxyID), nodesessions.NewReportingTracker("http://proxy-11", "proxy-11", "proxy"))
	srv.SetGrantAuthorizer(corebackend.NewGrants(wireCore{authority: core, proxyID: proxyauthtest.ProxyID}, corebackend.GrantsOptions{}))

	for _, tc := range proxyauthtest.Cases() {
		t.Run(tc.Name, func(t *testing.T) {
			got := get(t, srv, tc.Session, tc.Token(t))
			if got.status != tc.Status || got.code != tc.Code {
				t.Fatalf("answer = %+v, want %d %q", got, tc.Status, tc.Code)
			}
			if tc.Status == http.StatusOK && got.body != "0123456789" {
				t.Fatalf("media = %q", got.body)
			}
		})
	}
}
