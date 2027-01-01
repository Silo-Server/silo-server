package apiv2

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/tv"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

const homeRowsToken = "tok-home-rows"

// homeRowsWalk is the On Now row routes and the section routes over the real
// handlers and a database, for one account with one profile and two of the
// administrator's Home sections.
type homeRowsWalk struct {
	t             *testing.T
	h             http.Handler
	pool          *pgxpool.Pool
	tvOn          *bool
	account       int
	profile       string
	first, second string // the administrator's Home sections
	suffix        string
	// liveTV is whether the profile may watch live TV.
	liveTV   *bool
	deps     Dependencies
	homeRows *handlers.TVHomeRowsHandler
}

// serve rebuilds the routes over svc in place of the walk's own handler.
func (w *homeRowsWalk) serve(svc TVHomeRowsService) {
	w.deps.TVHomeRows = svc
	w.h = newTestHandler(w.t, w.deps)
}

// hidesGroup shows every channel source but one group, while the profile
// may watch live TV.
type hidesGroup struct {
	group  string
	liveTV *bool
}

func (s hidesGroup) LiveTVAllowed(context.Context, access.Scope) (bool, error) { return *s.liveTV, nil }

func (s hidesGroup) OnNowSourceVisible(_ context.Context, _ access.Scope, source tv.HomeRowSource) (bool, error) {
	return *s.liveTV && source.Group != s.group, nil
}

// switchableTV answers the TV capability as tvOn says.
type switchableTV struct {
	fakeTV
	on *bool
}

func (s switchableTV) TVEnabled(context.Context) (bool, error) { return *s.on, nil }

func newHomeRowsWalk(t *testing.T) *homeRowsWalk {
	t.Helper()
	pool := viewerAccessTestPool(t)
	ctx := t.Context()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
	w := &homeRowsWalk{t: t, pool: pool, suffix: suffix, profile: "p-home-rows-" + suffix, tvOn: new(true), liveTV: new(true)}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role, live_access) VALUES ($1, 'user', 'all') RETURNING id`, "home-rows-"+suffix).Scan(&w.account); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mustExec(t, pool, `DELETE FROM users WHERE id = $1`, w.account) })
	provider := pgstore.NewPostgresProvider(pool)
	store, err := provider.ForUser(ctx, w.account)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateProfile(ctx, userstore.Profile{ID: w.profile, Name: "Walker", IsPrimary: true}); err != nil {
		t.Fatal(err)
	}

	repo := sections.NewRepository(pool)
	svc := handlers.NewSectionHandler(repo, sections.NewFetcher(pool))
	svc.StoreProvider = provider
	svc.FolderRepo = catalogpkg.NewFolderRepository(pool)
	create := func(title string) string {
		row, err := svc.CreateAdminSection(ctx, handlers.AdminSectionCreate{Scope: "home", SectionType: string(sections.SectionRecentlyAdded),
			Title: title + " " + suffix, ItemLimit: 10, Config: json.RawMessage(`{}`), Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = repo.Delete(context.Background(), row.ID) })
		return row.ID
	}
	w.first, w.second = create("Walk first"), create("Walk second")

	tvRepo := tv.NewRepository(pool)
	homeRows := &handlers.TVHomeRowsHandler{Store: tvRepo, Sources: hidesGroup{group: "Kept from you", liveTV: w.liveTV}, Sections: svc}
	w.homeRows = homeRows
	// The administrator's rows are the server's: put back what was there.
	before, _ := tvRepo.AdminHomeRows(ctx)
	t.Cleanup(func() {
		now, _ := tvRepo.AdminHomeRows(context.Background())
		_ = tvRepo.ReplaceAdminHomeRows(context.Background(), tv.HomeRowsRevision(now), before)
	})

	deps := scopedViewerDeps(t, &access.Scope{}, svc, &fakeLibraryViews{})
	users := map[int]*models.User{w.account: {ID: w.account, Role: "user", Enabled: true}, 2: {ID: 2, Role: "admin", Enabled: true}}
	claims := map[string]*auth.Claims{
		homeRowsToken: {UserID: w.account, Role: "user", SessionID: "s1", TokenType: auth.TokenTypeAccess,
			RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))}},
		adminToken: {UserID: 2, Role: "admin", SessionID: "s2", TokenType: auth.TokenTypeAccess},
	}
	deps.Auth = apimw.NewAuthMiddleware(fakeTokens{claims}, fakeSessions{map[string]string{"s1": "user", "s2": "admin"}}, fakeAPIKeys{}, fakeUsers{users})
	deps.ViewerAccess = apimw.NewViewerAccessMiddleware(walkerResolver{profile: w.profile})
	deps.HomeSections, deps.ProfileSections, deps.AdminSections = svc, svc, svc
	deps.Recipes = &handlers.RecipeHandler{}
	settings := tv.DefaultSettings()
	settings.Enabled = true
	deps.TV = switchableTV{fakeTV: fakeTV{settings: settings}, on: w.tvOn}
	deps.TVHomeRows = homeRows
	w.deps = deps
	w.h = newTestHandler(t, deps)
	return w
}

// walkerResolver verifies the walk's one profile.
type walkerResolver struct{ profile string }

func (r walkerResolver) Resolve(_ context.Context, in access.ResolveInput) (access.Scope, error) {
	if in.ProfileID != "" && in.ProfileID != r.profile {
		return access.Scope{}, access.ErrProfileNotFound
	}
	return access.Scope{UserID: in.UserID, ProfileID: in.ProfileID, ProfileVerified: true}, nil
}

func (w *homeRowsWalk) viewer() map[string]string {
	return with(bearer(homeRowsToken), "X-Profile-Id", w.profile)
}

type homeRowsAnswer struct {
	Items []TVHomeRow `json:"items"`
}

// rows is the profile's On Now rows, as "title@after[/hidden]" in order.
func (w *homeRowsWalk) rows(editing bool) []string {
	w.t.Helper()
	path := Prefix + "/tv/home-rows"
	if editing {
		path += "?editing=true"
	}
	rec := do(w.t, w.h, http.MethodGet, path, "", w.viewer())
	if rec.Code != http.StatusOK {
		w.t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body.String())
	}
	var body homeRowsAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		w.t.Fatal(err)
	}
	names := map[string]string{w.first: "first", w.second: "second"}
	var out []string
	for _, row := range body.Items {
		after := "top"
		if row.After != nil {
			after = names[*row.After]
			if after == "" {
				after = "other"
			}
		}
		s := row.Title + "@" + after
		if row.Hidden {
			s += "/hidden"
		}
		out = append(out, s)
	}
	return out
}

func (w *homeRowsWalk) adminRows() (string, []AdminTVHomeRow) {
	w.t.Helper()
	rec := do(w.t, w.h, http.MethodGet, Prefix+"/admin/tv/home-rows", "", bearer(adminToken))
	if rec.Code != http.StatusOK {
		w.t.Fatalf("GET admin rows: %d %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Items []AdminTVHomeRow `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		w.t.Fatal(err)
	}
	return rec.Header().Get("ETag"), body.Items
}

func (w *homeRowsWalk) send(method, path string, body any, headers map[string]string) int {
	w.t.Helper()
	raw, _ := json.Marshal(body)
	rec := do(w.t, w.h, method, path, string(raw), headers)
	if rec.Code >= 300 && rec.Code != http.StatusPreconditionFailed {
		w.t.Logf("%s %s: %d %s", method, path, rec.Code, rec.Body.String())
	}
	return rec.Code
}

// The administrator's On Now rows and a profile's own live apart from the
// page's sections: the routes of their own place them after a section, the
// profile sees only the ones whose channels it is shown, and no section
// route ever names one, whatever the client sends.
func TestOnNowRowsLiveApartFromSectionsDB(t *testing.T) {
	w := newHomeRowsWalk(t)
	admin := bearer(adminToken)

	// The administrator lays out two rows; a write over a stale read is refused.
	tag, _ := w.adminRows()
	rows := map[string]any{"items": []map[string]any{
		{"title": "Studio now " + w.suffix, "source": "favorites", "item_limit": 12, "after": w.first, "enabled": true},
		{"title": "Kept " + w.suffix, "source": "group", "group": "Kept from you", "item_limit": 12, "after": nil, "enabled": true},
	}}
	if code := w.send(http.MethodPut, Prefix+"/admin/tv/home-rows", rows, with(admin, "If-Match", tag)); code != http.StatusOK {
		t.Fatalf("the administrator's write: %d", code)
	}
	if code := w.send(http.MethodPut, Prefix+"/admin/tv/home-rows", rows, with(admin, "If-Match", tag)); code != http.StatusPreconditionFailed {
		t.Errorf("a write over a stale read: %d, want 412", code)
	}
	_, saved := w.adminRows()
	studio := saved[0].ID

	// The profile sees the row of channels it is shown, after the first section.
	studioName := "Studio now " + w.suffix + "@first"
	if got := w.rows(false); !equalRows(got, studioName) {
		t.Errorf("Home rows: %v, want %s alone", got, studioName)
	}

	// No section route names a row, for the web or an app.
	for _, path := range []string{"/home/layout", "/home/layout?include_items=2", "/home/sections", "/profile/sections",
		"/profile/sections/settings", "/profile/sections/baseline", "/sections/recipes"} {
		for _, headers := range []map[string]string{w.viewer(), with(w.viewer(), "X-Silo-Section-Types", "tv_on_now")} {
			body := do(t, w.h, http.MethodGet, Prefix+path, "", headers).Body.String()
			for _, s := range []string{"tv_on_now", studio, saved[1].ID, "Studio now", "Kept " + w.suffix} {
				if strings.Contains(body, s) {
					t.Errorf("%s names %q of an On Now row", path, s)
				}
			}
		}
	}

	// The profile adds a row after the second section and hides the studio row.
	mine := map[string]any{"items": []map[string]any{
		{"id": studio, "own": false, "after": w.first, "hidden": true},
		{"own": true, "title": "Mine " + w.suffix, "source": "group", "group": "News", "item_limit": 8, "after": w.second},
		{"id": saved[1].ID, "own": false, "after": nil, "hidden": true},
	}}
	if code := w.send(http.MethodPut, Prefix+"/tv/home-rows", mine, with(w.viewer(), "If-Match", w.profileTag())); code != http.StatusNoContent {
		t.Fatalf("the profile's write: %d", code)
	}
	if got := w.rows(false); !equalRows(got, "Mine "+w.suffix+"@second") {
		t.Errorf("Home rows after the profile's write: %v", got)
	}
	if got := w.rows(true); !equalRows(got, studioName+"/hidden", "Mine "+w.suffix+"@second") {
		t.Errorf("editor rows: %v", got)
	}
	var choices int
	if err := w.pool.QueryRow(t.Context(), `SELECT count(*) FROM tv_home_row_choices WHERE profile_id = $1 AND row_id = $2`, w.profile, saved[1].ID).Scan(&choices); err != nil || choices != 0 {
		t.Errorf("a choice about the row the profile is not shown was stored (%d, %v)", choices, err)
	}

	// An app saving the page's sections whole leaves the rows alone; the
	// profile hiding the second section puts its row after the first.
	if code := w.send(http.MethodPut, Prefix+"/profile/sections", map[string]any{"overrides": []map[string]any{
		{"id": "o-second-" + w.suffix, "section_id": w.second, "hidden": true}}}, w.viewer()); code != http.StatusNoContent {
		t.Fatalf("the section write: %d", code)
	}
	if got := w.rows(false); !equalRows(got, "Mine "+w.suffix+"@first") {
		t.Errorf("Home rows with the second section hidden: %v, want Mine after the first", got)
	}
	if got := w.rows(true); !equalRows(got, studioName+"/hidden", "Mine "+w.suffix+"@second") {
		t.Errorf("editor rows with the second section hidden: %v, want Mine still after the second", got)
	}

	// A reset brings back the administrator's layout.
	if code := w.send(http.MethodDelete, Prefix+"/tv/home-rows", nil, w.viewer()); code != http.StatusNoContent {
		t.Fatalf("the reset: %d", code)
	}
	if got := w.rows(false); !equalRows(got, studioName) {
		t.Errorf("Home rows after the reset: %v", got)
	}

	// While TV is off the routes say so.
	*w.tvOn = false
	if rec := do(t, w.h, http.MethodGet, Prefix+"/tv/home-rows", "", w.viewer()); rec.Code != http.StatusConflict {
		t.Errorf("rows while TV is off: %d, want 409", rec.Code)
	}
}

func equalRows(got []string, want ...string) bool {
	return fmt.Sprint(got) == fmt.Sprint(want)
}
