package api

import (
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/branding"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/database/databasetest"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/serversettings"
	"github.com/Silo-Server/silo-server/internal/streamtelemetry"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// A Watch Party guest's pass opens the guest routes and nothing else: on every
// other route of the server it gets what a request without a credential gets.
// The guest routes in turn take no other credential. Every registered route is
// asked, so a new one is covered without being listed here.
func TestPartyGuestPassOpensOnlyGuestRoutesDB(t *testing.T) {
	pool := databasetest.New(t)
	cfg, err := config.LoadFromDB(map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Auth.JWTSecret = "party-guest-routes-test-secret-0123456789"
	cfg.Auth.AccessTokenExpiry = time.Hour
	cipher, err := secret.New([]byte("party-guest-routes-master-key-0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = client.Close() })
	var routes []streamtelemetry.WalkedRoute
	router := newChiRouter(Dependencies{DB: pool, Config: cfg, SecretCipher: cipher, RedisClient: client,
		UserStoreProvider: pgstore.NewPostgresProvider(pool),
		SessionMgr:        playback.NewSessionManager(0, 0), FileRepo: scanner.NewFileRepository(pool), FolderRepo: catalog.NewFolderRepository(pool),
		BrandingService: branding.NewService(serversettings.NewServerSettingsRepo(pool), nil),
		v2RouteSnapshot: func(v2 []streamtelemetry.WalkedRoute) { routes = v2 }})
	native, err := streamtelemetry.WalkRoutes(router.(chi.Routes))
	if err != nil {
		t.Fatal(err)
	}
	routes = append(routes, native...)

	const pass = "wpg_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	hash := sha256.Sum256([]byte(pass))
	room, login := uuid.NewString(), uuid.NewString()
	var host int
	if err := pool.QueryRow(t.Context(), `INSERT INTO users(username,role) VALUES('party-host','admin') RETURNING id`).Scan(&host); err != nil {
		t.Fatal(err)
	}
	for _, seed := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO server_settings(key,value) VALUES('watch_party.guests_enabled','true')`, nil},
		{`INSERT INTO user_profiles(user_id,id,name) VALUES($1,'host','Host')`, []any{host}},
		{`INSERT INTO auth_sessions(id,user_id,expires_at) VALUES($1,$2,now()+interval '1 day')`, []any{login, host}},
		{`INSERT INTO watch_together_rooms(id,code,join_token,host_user_id,host_profile_id,phase) VALUES($1,$1,$1,$2,'host','lobby')`, []any{room, host}},
		{`INSERT INTO watch_together_guests(id,room_id,host_user_id,host_profile_id,invite_hash,expires_at,claimed_at,display_name,pass_hash)
			VALUES(gen_random_uuid(),$1,$2,'host',$3,now()+interval '1 day',now(),'Ada',$3)`, []any{room, host, hash[:]}},
	} {
		if _, err := pool.Exec(t.Context(), seed.sql, seed.args...); err != nil {
			t.Fatal(err)
		}
	}
	account, err := auth.NewJWTService(cfg.Auth.JWTSecret, time.Hour, time.Hour).GenerateAccessToken(host, models.RoleAdmin, login)
	if err != nil {
		t.Fatal(err)
	}
	key, err := auth.NewAPIKeyRepository(pool).Create(t.Context(), host, "routes", nil)
	if err != nil {
		t.Fatal(err)
	}

	param := regexp.MustCompile(`\{[^}]+\}`)
	send := func(route streamtelemetry.WalkedRoute, bearer, query string) int {
		path := param.ReplaceAllString(route.Pattern, "11111111-1111-4111-8111-111111111111")
		path = strings.ReplaceAll(path, "*", "x")
		req := httptest.NewRequest(route.Method, path+query, nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec.Code
	}
	const guestPrefix = "/api/v2/watch-party-guest/"
	// The routes a guest uses before the pass is theirs, and the socket, which
	// has its own ticket.
	public := []string{guestPrefix + "lookup", guestPrefix + "claim", guestPrefix + "ws"}
	refused := func(status int) bool { return status == http.StatusUnauthorized || status == http.StatusForbidden }

	// The pass, the account and the key are all live.
	for credential, path := range map[string]string{pass: guestPrefix + "playback/capabilities", account: "/api/v2/admin/users", key.Key: "/api/v2/admin/users"} {
		if status := send(streamtelemetry.WalkedRoute{Method: http.MethodGet, Pattern: path}, credential, ""); status != http.StatusOK {
			t.Fatalf("GET %s with its own credential: %d", path, status)
		}
	}

	guestRoutes := 0
	unauthorized := 0
	for _, route := range routes {
		if strings.HasPrefix(route.Pattern, guestPrefix) {
			if slices.Contains(public, route.Pattern) {
				continue
			}
			guestRoutes++
			for name, credential := range map[string]string{"no credential": "", "an account token": account, "an API key": key.Key} {
				if status := send(route, credential, ""); status != http.StatusUnauthorized {
					t.Errorf("%s %s with %s: %d, want 401", route.Method, route.Pattern, name, status)
				}
			}
			if status := send(route, "", "?token="+pass); status != http.StatusUnauthorized {
				t.Errorf("%s %s with the pass in the URL: %d, want 401", route.Method, route.Pattern, status)
			}
			continue
		}
		anonymous := send(route, "", "")
		if anonymous == http.StatusUnauthorized {
			unauthorized++
		}
		for name, status := range map[string]int{"as the bearer": send(route, pass, ""), "in the URL": send(route, "", "?token="+pass)} {
			if refused(anonymous) && !refused(status) || anonymous >= 400 && status < 400 {
				t.Errorf("%s %s with a guest's pass %s: %d, without a credential %d", route.Method, route.Pattern, name, status, anonymous)
			}
		}
	}
	if unauthorized < 500 || guestRoutes < 6 {
		t.Fatalf("%d routes asked for a credential, and %d are a guest's; the router is not wired", unauthorized, guestRoutes)
	}
}
