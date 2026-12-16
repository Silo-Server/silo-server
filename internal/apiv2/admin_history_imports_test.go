package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/historyimport"
)

type fakeAdminHistoryImports struct {
	AdminHistoryImportService
	source  historyimport.Source
	mapping historyimport.UserMapping
	run     historyimport.Run
	writes  int
	race    bool

	// users and plex are the failures the two source-server calls answer
	// with; nil means the call succeeds.
	users    []historyimport.ExternalUser
	usersErr error
	plexErr  error

	// runOpts records the options each run and bulk-run call received;
	// runErr, when set, is what both answer with.
	runOpts []historyimport.AdminRunOptions
	runErr  error

	// mappingSources records the source each mappings list asked for; nil
	// means every source.
	mappingSources []*int
}

func fixtureAdminHistoryImports() *fakeAdminHistoryImports {
	return &fakeAdminHistoryImports{source: historyimport.Source{ID: 1, Name: "Source", SourceType: "emby", BaseURL: "https://source.example.test", Enabled: true, HasAdminToken: true, Revision: 1}, mapping: historyimport.UserMapping{ID: 2, SourceID: 1, ExternalUserID: "external", ExternalUserName: "Example", SiloUserID: 3, SiloProfileID: "profile", SiloUsername: "household", SiloProfileName: "Sam", Revision: 2}, run: historyimport.Run{ID: "run-1", UserID: 3, ProfileID: "profile", SourceType: "emby", ConnectionMode: "admin_token", Status: "queued", CreatedAt: fixedTime()}}
}
func (f *fakeAdminHistoryImports) GetAdminSource(context.Context, int) (*historyimport.Source, error) {
	r := f.source
	return &r, nil
}
func (f *fakeAdminHistoryImports) GetMapping(context.Context, int) (*historyimport.UserMapping, error) {
	r := f.mapping
	return &r, nil
}
func (f *fakeAdminHistoryImports) UpdateMappingConditional(_ context.Context, _ int, _ historyimport.UpdateMappingInput, guard historyimport.MappingGuard) (*historyimport.UserMapping, error) {
	return &f.mapping, guard(&f.mapping)
}
func (f *fakeAdminHistoryImports) UpdateSourceConditional(_ context.Context, _ int, in historyimport.UpdateSourceInput, rev int64) (*historyimport.Source, error) {
	if f.race {
		f.source.Revision++
		return nil, historyimport.ErrStaleRevision
	}
	if rev != -1 && rev != f.source.Revision {
		return nil, historyimport.ErrStaleRevision
	}
	f.writes++
	f.source.Revision++
	if in.Name != nil {
		f.source.Name = *in.Name
	}
	r := f.source
	return &r, nil
}
func (f *fakeAdminHistoryImports) DeleteSourceConditional(_ context.Context, _ int, rev int64) error {
	if rev != -1 && rev != f.source.Revision {
		return historyimport.ErrStaleRevision
	}
	f.writes++
	return nil
}
func (f *fakeAdminHistoryImports) ClearSourceAdminTokenConditional(ctx context.Context, id int, rev int64) (*historyimport.Source, error) {
	return f.UpdateSourceConditional(ctx, id, historyimport.UpdateSourceInput{}, rev)
}
func (f *fakeAdminHistoryImports) ListAdminSources(context.Context) ([]historyimport.Source, error) {
	return []historyimport.Source{f.source, {ID: 4, Name: "Second", Revision: 3}}, nil
}
func (f *fakeAdminHistoryImports) CreateAdminRun(_ context.Context, _ int, opts historyimport.AdminRunOptions) (*historyimport.Run, error) {
	f.runOpts = append(f.runOpts, opts)
	if f.runErr != nil {
		return nil, f.runErr
	}
	f.writes++
	r := f.run
	return &r, nil
}
func (f *fakeAdminHistoryImports) GetAdminRun(context.Context, string) (*historyimport.Run, error) {
	r := f.run
	return &r, nil
}
func (f *fakeAdminHistoryImports) BulkCreateAdminRuns(_ context.Context, _ int, opts historyimport.AdminRunOptions) (*historyimport.BulkRunResult, error) {
	f.runOpts = append(f.runOpts, opts)
	if f.runErr != nil {
		return nil, f.runErr
	}
	return &historyimport.BulkRunResult{Outcomes: []historyimport.BulkRunOutcome{{MappingID: 2, Status: "accepted", Run: &f.run}, {MappingID: 3, Status: "active", Run: &f.run}, {MappingID: 4, Status: historyimport.RunStatusFailed, Error: "secret-token"}}}, nil
}
func adminHistoryHandler(f *fakeAdminHistoryImports) http.Handler {
	deps := requestDeps(fixtureRequests())
	deps.AdminHistoryImports = f
	return NewHandler(deps)
}
func TestAdminHistorySourceGuards(t *testing.T) {
	f := fixtureAdminHistoryImports()
	h := adminHistoryHandler(f)
	path := Prefix + "/admin/history-import-sources/1"
	read := do(t, h, http.MethodGet, path, "", actingRequestAdmin)
	if read.Code != 200 {
		t.Fatal(read.Code, read.Body.String())
	}
	tag := read.Header().Get("ETag")
	if tag == "" {
		t.Fatal("missing tag")
	}
	for _, field := range []string{"created_at", "updated_at", "revision", "\"admin_token\""} {
		if strings.Contains(read.Body.String(), field) {
			t.Fatal("noncanonical editor", read.Body.String())
		}
	}
	requireProblem(t, do(t, h, http.MethodPut, path, `{"name":"Edited"}`, actingRequestAdmin), TypePreconditionRequired)
	requireProblem(t, do(t, h, http.MethodPut, path, `{"name":"Edited"}`, with(actingRequestAdmin, "If-Match", `"stale"`)), TypePreconditionFailed)
	if f.writes != 0 {
		t.Fatal("precondition effects")
	}
	saved := do(t, h, http.MethodPut, path, `{"name":"Edited"}`, with(actingRequestAdmin, "If-Match", tag))
	if saved.Code != 200 || saved.Header().Get("ETag") == tag {
		t.Fatal(saved.Code, saved.Body.String())
	}
	f.race = true
	raced := do(t, h, http.MethodPut, path, `{"name":"Raced"}`, with(actingRequestAdmin, "If-Match", saved.Header().Get("ETag")))
	requireProblem(t, raced, TypePreconditionFailed)
	if raced.Header().Get("ETag") == saved.Header().Get("ETag") {
		t.Fatal("stale response tag")
	}
	f.race = false
	deleted := do(t, h, http.MethodDelete, Prefix+"/admin/history-imports/sources/1/token", "", with(actingRequestAdmin, "If-Match", "*"))
	if deleted.Code != 204 || deleted.Body.Len() != 0 || deleted.Header().Get("ETag") != "" {
		t.Fatal(deleted.Code, deleted.Body.String(), deleted.Header())
	}
}
func TestAdminHistoryListCursorAndAuthority(t *testing.T) {
	f := fixtureAdminHistoryImports()
	h := adminHistoryHandler(f)
	path := Prefix + "/admin/history-import-sources"
	requireProblem(t, do(t, h, http.MethodGet, path, "", requestOwner), TypePermissionDenied)
	first := do(t, h, http.MethodGet, path+"?limit=1", "", actingRequestAdmin)
	if first.Code != 200 {
		t.Fatal(first.Body.String())
	}
	var page Collection[AdminHistoryImportSource]
	if err := json.Unmarshal(first.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || !page.Page.HasMore {
		t.Fatal(first.Body.String())
	}
	next := do(t, h, http.MethodGet, path+"?limit=1&cursor="+page.Page.NextCursor, "", actingRequestAdmin)
	if next.Code != 200 || !strings.Contains(next.Body.String(), `"id":"4"`) {
		t.Fatal(next.Code, next.Body.String())
	}
	requireProblem(t, do(t, h, http.MethodGet, Prefix+"/admin/history-imports/mappings?source_id=1&cursor="+page.Page.NextCursor, "", actingRequestAdmin), TypeInvalidCursor)
}

func (f *fakeAdminHistoryImports) ListMappings(_ context.Context, source *int) ([]historyimport.UserMapping, error) {
	f.mappingSources = append(f.mappingSources, source)
	return []historyimport.UserMapping{f.mapping}, nil
}

// source_id is optional in the spec: without it the list names every
// source's mappings, as the runs list does, and with it only that source's.
func TestAdminHistoryMappingsListWithoutSourceListsEverySource(t *testing.T) {
	f := fixtureAdminHistoryImports()
	h := adminHistoryHandler(f)
	path := Prefix + "/admin/history-imports/mappings"

	all := do(t, h, http.MethodGet, path, "", actingRequestAdmin)
	if all.Code != http.StatusOK || !strings.Contains(all.Body.String(), `"id":"2"`) {
		t.Fatal(all.Code, all.Body.String())
	}
	one := do(t, h, http.MethodGet, path+"?source_id=1", "", actingRequestAdmin)
	if one.Code != http.StatusOK {
		t.Fatal(one.Code, one.Body.String())
	}
	if len(f.mappingSources) != 2 || f.mappingSources[0] != nil || f.mappingSources[1] == nil || *f.mappingSources[1] != 1 {
		t.Fatalf("mappings lists asked for %v, want every source and then source 1", f.mappingSources)
	}
	requireProblem(t, do(t, h, http.MethodGet, path+"?source_id=0", "", actingRequestAdmin), TypeValidationFailed)
}

func (f *fakeAdminHistoryImports) CancelAdminRun(context.Context, string) error {
	switch f.run.Status {
	case historyimport.RunStatusCompleted, historyimport.RunStatusFailed:
		return historyimport.ErrRunNotCancelable
	case historyimport.RunStatusCancelled:
		return nil
	case "queued":
		f.run.Status = historyimport.RunStatusCancelled
	default:
		f.run.CancelRequested = true
	}
	return nil
}

func TestAdminHistoryLegacySourceAddressRedaction(t *testing.T) {
	f := fixtureAdminHistoryImports()
	f.source.BaseURL = "https://olduser:privatepass@source.example.test/base?api_key=privatekey#privatefragment"
	h := adminHistoryHandler(f)
	for _, path := range []string{"/admin/history-import-sources/1", "/admin/history-import-sources"} {
		r := do(t, h, http.MethodGet, Prefix+path, "", actingRequestAdmin)
		if r.Code != 200 || strings.Contains(r.Body.String(), "private") || strings.Contains(r.Body.String(), "olduser") || !strings.Contains(r.Body.String(), `"needs_reconfiguration":true`) {
			t.Fatal(r.Code, r.Body.String())
		}
	}
}

func (f *fakeAdminHistoryImports) CreateSource(context.Context, historyimport.CreateSourceInput) (*historyimport.Source, error) {
	r := f.source
	return &r, nil
}
func (f *fakeAdminHistoryImports) CreateMapping(context.Context, historyimport.CreateMappingInput) (*historyimport.UserMapping, error) {
	r := f.mapping
	return &r, nil
}

func (f *fakeAdminHistoryImports) DiscoverExternalUsers(context.Context, int) ([]historyimport.ExternalUser, error) {
	if f.usersErr != nil {
		return nil, f.usersErr
	}
	return f.users, nil
}
func (f *fakeAdminHistoryImports) AuthenticatePlex(context.Context, string, string) (string, error) {
	if f.plexErr != nil {
		return "", f.plexErr
	}
	return "plex-token", nil
}

// TestAdminHistorySourceCallFailuresKeepTheirStatus: neither call that leaves
// the server may collapse every failure onto the dependency problem. A source
// that does not exist is 404, a source with no admin token is 409, a source
// server that rejected the stored admin token is 409 as well, and plex.tv
// rejecting a password is a validation failure; only a source server that
// could not answer is 503.
func TestAdminHistorySourceCallFailuresKeepTheirStatus(t *testing.T) {
	users := Prefix + "/admin/history-imports/sources/1/users"
	login := Prefix + "/admin/history-imports/plex/login"
	credentials := `{"username":"owner","password":"private-password"}`
	cases := []struct {
		name    string
		method  string
		path    string
		body    string
		fail    func(*fakeAdminHistoryImports)
		problem ProblemType
	}{
		{"missing source", http.MethodGet, users, "", func(f *fakeAdminHistoryImports) { f.usersErr = historyimport.ErrSourceNotFound }, TypeNotFound},
		{"no admin token", http.MethodGet, users, "", func(f *fakeAdminHistoryImports) { f.usersErr = historyimport.ErrNoAdminToken }, TypeConflict},
		{"source unreachable", http.MethodGet, users, "", func(f *fakeAdminHistoryImports) { f.usersErr = errors.New("dial tcp: connection refused") }, TypeDependencyUnavailable},
		{"source rejected the stored token", http.MethodGet, users, "", func(f *fakeAdminHistoryImports) {
			f.usersErr = historyimport.UpstreamHTTPError(http.StatusUnauthorized)
		}, TypeConflict},
		{"source failed", http.MethodGet, users, "", func(f *fakeAdminHistoryImports) {
			f.usersErr = historyimport.UpstreamHTTPError(http.StatusBadGateway)
		}, TypeDependencyUnavailable},
		{"plex rejected the credentials", http.MethodPost, login, credentials, func(f *fakeAdminHistoryImports) {
			f.plexErr = handlers.HistoryImportUpstreamAPIError(http.StatusUnauthorized)
		}, TypeValidationFailed},
		{"plex could not answer", http.MethodPost, login, credentials, func(f *fakeAdminHistoryImports) {
			f.plexErr = handlers.HistoryImportUpstreamAPIError(http.StatusBadGateway)
		}, TypeDependencyUnavailable},
		{"plex answered with something else", http.MethodPost, login, credentials, func(f *fakeAdminHistoryImports) {
			f.plexErr = errors.New("plex: authentication response had no token")
		}, TypeDependencyUnavailable},
	}
	f := fixtureAdminHistoryImports()
	h := adminHistoryHandler(f)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			*f = *fixtureAdminHistoryImports()
			c.fail(f)
			r := do(t, h, c.method, c.path, c.body, actingRequestAdmin)
			requireProblem(t, r, c.problem)
			if strings.Contains(r.Body.String(), "private-password") {
				t.Fatal("credential echoed", r.Body.String())
			}
		})
	}
}

func TestAdminHistoryMappingDestination(t *testing.T) {
	f := fixtureAdminHistoryImports()
	h := adminHistoryHandler(f)
	caps := do(t, h, http.MethodGet, Prefix+"/admin/history-imports/capabilities", "", actingRequestAdmin)
	var features map[string]any
	if err := json.Unmarshal(caps.Body.Bytes(), &features); err != nil || features["guarded_runs"] != true || features["guarded_profile_edits"] != true {
		t.Fatalf("missing destination checks for the profile editor: %s", caps.Body)
	}
	path := Prefix + "/admin/history-imports/mappings"
	list := do(t, h, http.MethodGet, path, "", actingRequestAdmin)
	detail := do(t, h, http.MethodGet, path+"/2", "", actingRequestAdmin)
	tag := detail.Header().Get("ETag")
	var page struct {
		Items []map[string]string `json:"items"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &page); err != nil || len(page.Items) != 1 {
		t.Fatal(list.Body.String())
	}
	if tag == "" || page.Items[0]["etag"] != tag || page.Items[0]["silo_username"] != "household" || page.Items[0]["silo_profile_name"] != "Sam" {
		t.Fatalf("list does not identify the editable destination: %s", list.Body)
	}
	f.mapping.SiloProfileName = "Lee"
	renamed := do(t, h, http.MethodGet, path+"/2", "", actingRequestAdmin)
	if !strings.Contains(renamed.Body.String(), `"silo_profile_name":"Lee"`) || renamed.Header().Get("ETag") == tag {
		t.Fatal("profile rename did not change the representation and tag", renamed.Body.String())
	}
	requireProblem(t, do(t, h, http.MethodPut, path+"/2", `{"silo_profile_id":"new"}`, with(actingRequestAdmin, "If-Match", tag)), TypePreconditionFailed)
}

// Hold the mapping until the request reaches its write. A concurrent rename
// changes the tag even though it leaves the mapping revision untouched.
func TestAdminImportDestinationGuardsDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	ctx := t.Context()
	var user, source, first, second int
	name := "import-" + uuid.NewString()
	if err := pool.QueryRow(ctx, "INSERT INTO users(username,role) VALUES($1,'user') RETURNING id", name).Scan(&user); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		mustExec(t, pool, "DELETE FROM users WHERE id=$1", user)
		mustExec(t, pool, "DELETE FROM history_import_sources WHERE id=$1", source)
	})
	mustExec(t, pool, "INSERT INTO user_profiles(user_id,id,name) VALUES ($1,'a','Sam'),($1,'b','Lee')", user)
	if err := pool.QueryRow(ctx, "INSERT INTO history_import_sources(name,source_type,base_url,admin_token,enabled) VALUES($1,'jellyfin','https://example.test','fixture',true) RETURNING id", name).Scan(&source); err != nil {
		t.Fatal(err)
	}
	for key, id := range map[string]*int{"one": &first, "two": &second} {
		if err := pool.QueryRow(ctx, "INSERT INTO history_import_user_mappings(source_id,external_user_id,silo_user_id,silo_profile_id) VALUES($1,$2,$3,'a') RETURNING id", source, key, user).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	deps := requestDeps(fixtureRequests())
	deps.AdminHistoryImports = historyimport.NewService(ctx, historyimport.NewRepository(pool, nil), nil)
	h := NewHandler(deps)
	path := Prefix + "/admin/history-imports/mappings/"
	mapping := path + strconv.Itoa(first)
	readTag := func(t *testing.T, id int) string {
		t.Helper()
		r := do(t, h, http.MethodGet, path+strconv.Itoa(id), "", actingRequestAdmin)
		if r.Code != 200 || r.Header().Get("ETag") == "" {
			t.Fatal(r.Code, r.Body.String())
		}
		return r.Header().Get("ETag")
	}

	t.Run("rename during edit", func(t *testing.T) {
		tag := readTag(t, first)
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err = tx.Exec(ctx, "SELECT id FROM history_import_user_mappings WHERE id=$1 FOR UPDATE", first); err != nil {
			t.Fatal(err)
		}
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			done <- do(t, h, http.MethodPut, mapping, `{"silo_profile_id":"b"}`, with(actingRequestAdmin, "If-Match", tag))
		}()
		wait, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		for blocked := false; !blocked; {
			if err = pool.QueryRow(wait, "SELECT EXISTS(SELECT FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid)))", tx.Conn().PgConn().PID()).Scan(&blocked); err != nil {
				t.Fatal(err)
			}
		}
		if _, err = tx.Exec(ctx, "UPDATE user_profiles SET name='Alex' WHERE user_id=$1 AND id='a'", user); err != nil {
			t.Fatal(err)
		}
		if err = tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		select {
		case r := <-done:
			requireProblem(t, r, TypePreconditionFailed)
			if current := readTag(t, first); current == tag || r.Header().Get("ETag") != current {
				t.Fatalf("expected updated ETag %s, got %s", current, r.Header().Get("ETag"))
			}
		case <-wait.Done():
			t.Fatal(wait.Err())
		}
	})
	checkBusyMappingTargets(t, pool, h, user, first, readTag(t, first))
	t.Run("run only reviewed destinations", func(t *testing.T) {
		tags := []string{readTag(t, first), readTag(t, second)}
		singleBody, _ := json.Marshal(AdminHistoryImportRunCreate{MappingETags: tags[:1]})
		bulkBody, _ := json.Marshal(AdminHistoryImportRunCreate{MappingETags: tags})
		checkReplacementRename(t, pool, h, user, mapping, tags[0])
		requireProblem(t, do(t, h, http.MethodPost, mapping+"/run", `{"mapping_etags":null}`, actingRequestAdmin), TypeValidationFailed)
		single := do(t, h, http.MethodPost, mapping+"/run", string(singleBody), actingRequestAdmin)
		if single.Code != 409 {
			t.Errorf("changed destination: %d %s", single.Code, single.Body)
		}
		bulk := do(t, h, http.MethodPost, Prefix+"/admin/history-imports/sources/"+strconv.Itoa(source)+"/bulk-run", string(bulkBody), actingRequestAdmin)
		var result AdminHistoryImportBulkOutput
		if err := json.Unmarshal(bulk.Body.Bytes(), &result.Body); err != nil || bulk.Code != 200 || result.Body.Accepted != 1 || result.Body.Failed != 1 {
			t.Fatal(bulk.Code, bulk.Body.String())
		}
		var queued int
		if err := pool.QueryRow(ctx, "SELECT mapping_id FROM history_import_runs WHERE user_id=$1", user).Scan(&queued); err != nil || queued != second {
			t.Fatalf("queued %d, want only mapping %d: %v", queued, second, err)
		}
	})
}

func checkBusyMappingTargets(t *testing.T, pool *pgxpool.Pool, h http.Handler, user, first int, tag string) {
	t.Helper()
	ctx := t.Context()
	mapping := Prefix + "/admin/history-imports/mappings/" + strconv.Itoa(first)
	// Account and profile deletes lock the parent first, then cascade to the mapping.
	for target, lock := range map[string]string{
		"account":         "SELECT id FROM users WHERE id=$1 FOR UPDATE",
		"current profile": "SELECT id FROM user_profiles WHERE user_id=$1 AND id='a' FOR UPDATE",
		"new profile":     "SELECT id FROM user_profiles WHERE user_id=$1 AND id='b' FOR UPDATE",
	} {
		t.Run("busy "+target, func(t *testing.T) {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err = tx.Exec(ctx, lock, user); err != nil {
				t.Fatal(err)
			}
			wait, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			bounded := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				h.ServeHTTP(w, r.WithContext(wait))
			})
			requireProblem(t, do(t, bounded, http.MethodPut, mapping, `{"silo_profile_id":"b"}`, with(actingRequestAdmin, "If-Match", tag)), TypeConflict)
			if _, err = tx.Exec(ctx, "SELECT id FROM history_import_user_mappings WHERE id=$1 FOR UPDATE NOWAIT", first); err != nil {
				t.Fatalf("mapping lock retained after conflict: %v", err)
			}
		})
	}
}

func checkReplacementRename(t *testing.T, pool *pgxpool.Pool, h http.Handler, user int, mapping, tag string) {
	t.Helper()
	// The mapping still points at a. Renaming b leaves its tag unchanged.
	mustExec(t, pool, "UPDATE user_profiles SET name='Pat' WHERE user_id=$1 AND id='b'", user)
	save := func(body string) *httptest.ResponseRecorder {
		return do(t, h, http.MethodPut, mapping, body, with(actingRequestAdmin, "If-Match", tag))
	}
	stale := save(`{"silo_profile_id":"b","expected_profile_name":"Lee"}`)
	requireProblem(t, stale, TypePreconditionFailed)
	if stale.Header().Get("ETag") != tag {
		t.Fatal("a rejected edit changed the mapping")
	}
	current := save(`{"silo_profile_id":"b","expected_profile_name":"Pat"}`)
	if current.Code != http.StatusOK || current.Header().Get("ETag") == tag {
		t.Fatalf("reviewed replacement: %d %s", current.Code, current.Body.String())
	}
}
