package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/database/dbtest"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/serversettings"
	"github.com/Silo-Server/silo-server/internal/tv"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// The TV switches and capacity are server-wide, so this walk needs a
// migrated database of its own. No server channels are needed for creation.
func TestPersonalChannelLifecycleDB(t *testing.T) {
	pool, err := pgxpool.New(t.Context(), dbtest.Own(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	mustExec(t, pool, `INSERT INTO server_settings (key,value) VALUES ('tv.enabled','true'),('tv.personal_channels_enabled','true')
		ON CONFLICT (key) DO UPDATE SET value='true'`)
	mustExec(t, pool, `INSERT INTO users (id,username,role) VALUES (1,'viewer','user')`)
	mustExec(t, pool, `INSERT INTO user_profiles (user_id,id,name) VALUES (1,'p-owner','Owner'),(1,'p-primary','Other')`)
	library := seedLibrary(t, pool, "Movies")
	seedLibrary(t, pool, "Shows")
	mustExec(t, pool, `INSERT INTO media_items (content_id,type,title,genres) VALUES ('film','movie','Movie',ARRAY['Comedy'])`)
	mustExec(t, pool, `INSERT INTO media_item_libraries (content_id,media_folder_id) VALUES ('film',$1)`, library)
	mustExec(t, pool, `INSERT INTO media_files (content_id,media_folder_id,file_path,duration,file_size) VALUES ('film',$1,'/film',5400,1)`, library)
	mustExec(t, pool, `INSERT INTO user_personal_collections (id,user_id,profile_id,creator_profile_id,name,native)
		VALUES ('source',1,'p-owner','p-owner','Pick',true)`)
	mustExec(t, pool, `INSERT INTO user_personal_collection_items (user_id,collection_id,media_item_id,position) VALUES (1,'source','film',0)`)

	deps := fixtureDeps()
	settings := handlers.NewTVSettingsHandler(serversettings.NewServerSettingsRepo(pool))
	projector := tv.NewProjector(tv.NewRepository(pool))
	projector.EnableLineupCache()
	settings.SetProjector(projector)
	deps.TVViewer = handlers.NewTVViewerHandler(projector, nil)
	deps.TV = settings
	deps.TVPersonal = tv.NewPersonalService(pool, pgstore.NewPostgresProvider(pool), func(ctx context.Context, userID int, profile string) (access.Scope, error) {
		return fakeResolver{}.Resolve(ctx, access.ResolveInput{UserID: userID, ProfileID: profile})
	}, nil)
	h := newTestHandler(t, deps)
	const root = Prefix + "/tv/personal-channels"
	send := func(method, path, body string, headers map[string]string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := do(t, h, method, path, body, headers)
		if r.Code != status {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, r.Code, status, r.Body.String())
		}
		return r
	}
	capabilities := func(handler http.Handler, token string) *PersonalChannelCapabilities {
		t.Helper()
		r := do(t, handler, http.MethodGet, Prefix+"/tv/capabilities", "", with(bearer(token), "X-Profile-Id", "p-owner"))
		if r.Code != http.StatusOK {
			t.Fatalf("capabilities: %d %s", r.Code, r.Body)
		}
		var doc TVCapabilities
		decodeBody(t, r.Body, &doc)
		return doc.PersonalChannels
	}
	if c := capabilities(h, memberToken); c == nil || !c.CanCreate || !c.CanRead || !c.CanPreview || !c.CanBulkCreate || c.Remaining != tv.MaxPersonalChannels {
		t.Fatalf("eligible viewer without a server lineup: %+v", c)
	}
	if c := capabilities(h, grantedAppToken); c != nil {
		t.Fatalf("private capability disclosed to granted app: %+v", c)
	}

	// An option cursor cannot continue a different search.
	options := send(http.MethodGet, root+"/options?kind=library&limit=1", "", tvTestViewer, http.StatusOK)
	var list Collection[PersonalChannelOption]
	decodeBody(t, options.Body, &list)
	if len(list.Items) != 1 || list.Items[0].Label != "Movies" || list.Page == nil || list.Page.NextCursor == "" {
		t.Fatalf("library options: %s", options.Body)
	}
	requireProblem(t, do(t, h, http.MethodGet, root+"/options?kind=library&q=Movies&cursor="+list.Page.NextCursor, "", tvTestViewer), TypeInvalidCursor)

	const draft = `{"request_id":"278cb5ad-d641-44a1-8b57-e2c4e9c7e785","name":"Evening","schedule_rule":{"sources":{"personal_collection_ids":["source"]},"ordering":"collection_order"}}`
	const bulk = `{"dry_run":true,"items":[` + draft + `]}`
	const shuffle = `{"request_id":"80aae323-73c6-4be5-a68f-27407fd8608b","name":"Shuffle","schedule_rule":{"ordering":"shuffle","rotation":{},"filter":{"groups":[{"match":"all","rules":[{"field":"genre","op":"is","value":"Comedy"}]}]}}}`
	const commit = `{"dry_run":false,"items":[` + draft + `,` + shuffle + `]}`
	invalid := strings.Replace(commit, `"rotation":{}`, `"rotation":{"episodes_per_turn":2}`, 1)
	requireTVValidationError(t, do(t, h, http.MethodPost, root+"/bulk-create", invalid, tvTestViewer), "body.items[1].schedule_rule.rotation", codeInvalid)
	// The same service validates both forms. Only a batch has indexes.
	const blank = `{"request_id":"278cb5ad-d641-44a1-8b57-e2c4e9c7e785","name":"Empty","schedule_rule":{"ordering":"added"}}`
	requireTVValidationError(t, do(t, h, http.MethodPost, root, blank, tvTestViewer), "body.schedule_rule.sources", codeInvalid)
	requireTVValidationError(t, do(t, h, http.MethodPost, root+"/bulk-create", `{"dry_run":true,"items":[`+blank+`]}`, tvTestViewer), "body.items[0].schedule_rule.sources", codeInvalid)
	review := send(http.MethodPost, root+"/bulk-create", bulk, tvTestViewer, http.StatusOK)
	var rows PersonalChannelBulkResult
	decodeBody(t, review.Body, &rows)
	if !rows.DryRun || rows.Remaining == nil || *rows.Remaining != tv.MaxPersonalChannels || len(rows.Items) != 1 || rows.Items[0].SeriesCount == nil || *rows.Items[0].SeriesCount != 0 || rows.Items[0].Channel != nil {
		t.Fatalf("review: %s", review.Body)
	}
	preview := send(http.MethodPost, root+"/preview", draft, tvTestViewer, http.StatusOK)
	var sample PersonalChannelPreview
	decodeBody(t, preview.Body, &sample)
	if sample.TitleCount != 1 || len(sample.Slots) == 0 || sample.Slots[0].Title != "Movie" || strings.Contains(preview.Body.String(), "file_id") {
		t.Fatalf("preview: %s", preview.Body)
	}
	create := send(http.MethodPost, root, draft, tvTestViewer, http.StatusCreated)
	var ch PersonalChannel
	decodeBody(t, create.Body, &ch)
	path, tag := create.Header().Get("Location"), create.Header().Get("ETag")
	if ch.ID == "" || path != root+"/"+string(ch.ID) || !strings.HasPrefix(tag, `"`) || ch.BuildState != "pending" || ch.ScheduleRule.Seed == nil || *ch.ScheduleRule.Seed != sample.Seed {
		t.Fatalf("created: %s %s %s", path, tag, create.Body)
	}
	requireProblem(t, do(t, h, http.MethodPost, root, strings.Replace(draft, "Evening", "Morning", 1), tvTestViewer), TypeConflict)
	other := with(tvTestViewer, "X-Profile-Id", "p-primary")
	requireProblem(t, do(t, h, http.MethodDelete, path, "", other), TypeNotFound)
	read := send(http.MethodGet, path, "", tvTestViewer, http.StatusOK)
	var detail struct {
		Rule json.RawMessage `json:"schedule_rule"`
	}
	decodeBody(t, read.Body, &detail)
	if read.Header().Get("ETag") != tag || !strings.Contains(string(detail.Rule), `"personal_collection_ids":["source"]`) {
		t.Fatalf("owner detail: %s", read.Body)
	}
	// The editor can resubmit the exact rule returned by GET.
	edit := `{"name":"Later","schedule_rule":` + string(detail.Rule) + `}`
	editPreview := `{"channel_id":"` + string(ch.ID) + `",` + edit[1:]
	requireProblem(t, do(t, h, http.MethodPost, root+"/preview", editPreview, tvTestViewer), TypePreconditionRequired)
	match := with(tvTestViewer, "If-Match", tag)
	send(http.MethodPost, root+"/preview", editPreview, match, http.StatusOK)
	updated := send(http.MethodPut, path, edit, match, http.StatusOK)
	newTag := updated.Header().Get("ETag")
	stale := do(t, h, http.MethodDelete, path, "", match)
	requireProblem(t, stale, TypePreconditionFailed)
	if newTag == "" || newTag == tag || stale.Header().Get("ETag") != newTag {
		t.Fatalf("stale validator: %q before, %q after, %q reported", tag, newTag, stale.Header().Get("ETag"))
	}

	// Same profile, read-only key. The capability reflects the credential.
	deps.Auth = apimw.NewAuthMiddleware(fakeTokens{}, fakeSessions{}, fakeAPIKeys{map[string]*models.APIKey{
		"sa_read": {ID: 1, UserID: 1, ProfileID: "p-owner", Scopes: []string{auth.ScopeTVChannelsRead}},
	}}, fakeUsers{map[int]*models.User{1: {ID: 1, Role: "user", Enabled: true}}})
	if c := capabilities(newTestHandler(t, deps), "sa_read"); c == nil || !c.CanRead || c.CanPreview || c.CanCreate || c.CanBulkCreate || c.Remaining != tv.MaxPersonalChannels-1 {
		t.Fatalf("read-only key: %+v", c)
	}

	// A bulk retry may contain a previously committed single creation.
	saved := send(http.MethodPost, root+"/bulk-create", commit, tvTestViewer, http.StatusOK)
	var batch PersonalChannelBulkResult
	decodeBody(t, saved.Body, &batch)
	if batch.DryRun || batch.Remaining != nil || len(batch.Items) != 2 || batch.Items[0].Channel == nil || batch.Items[0].Channel.ID != ch.ID ||
		batch.Items[1].Channel == nil || batch.Items[1].Channel.ScheduleRule.Rotation == nil || *batch.Items[1].Channel.ScheduleRule.Rotation != (AdminTVScheduleRotation{}) {
		t.Fatalf("commit: %s", saved.Body)
	}
	first := send(http.MethodGet, root+"?limit=1", "", tvTestViewer, http.StatusOK)
	var page Collection[PersonalChannel]
	decodeBody(t, first.Body, &page)
	if len(page.Items) != 1 || page.Items[0].ID != batch.Items[1].Channel.ID || page.Page == nil || page.Page.NextCursor == "" {
		t.Fatalf("first page: %s", first.Body)
	}
	next := root + "?cursor=" + page.Page.NextCursor
	requireProblem(t, do(t, h, http.MethodGet, next, "", other), TypeInvalidCursor)
	second := send(http.MethodGet, next, "", tvTestViewer, http.StatusOK)
	decodeBody(t, second.Body, &page)
	if len(page.Items) != 1 || page.Items[0].ID != ch.ID || page.Page == nil || page.Page.HasMore {
		t.Fatalf("second page: %s", second.Body)
	}
	// Build a real timeline before reading it through both kinds of session.
	// The same cached profile must not let an app granted catalog reads
	// acquire the private lineup or reach it directly by id.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	worker := make(chan struct{})
	go func() { defer close(worker); deps.TVPersonal.Run(ctx) }()
	defer func() { cancel(); <-worker }()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		result := send(http.MethodGet, path, "", tvTestViewer, http.StatusOK)
		var current PersonalChannel
		decodeBody(t, result.Body, &current)
		if current.BuildState == "ready" {
			newTag = result.Header().Get("ETag")
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("build state %s: %v", current.BuildState, ctx.Err())
		case <-tick.C:
		}
	}
	direct := Prefix + "/tv/channels/" + string(ch.ID)
	send(http.MethodGet, direct, "", tvTestViewer, http.StatusOK)
	grant := with(bearer(grantedAppToken), "X-Profile-Id", "p-owner")
	send(http.MethodGet, direct, "", grant, http.StatusNotFound)
	listing := send(http.MethodGet, Prefix+"/tv/channels?include_personal=true", "", grant, http.StatusOK)
	if strings.Contains(listing.Body.String(), string(ch.ID)) {
		t.Fatal("private channel listed for granted app")
	}
	send(http.MethodDelete, path, "", with(tvTestViewer, "If-Match", newTag), http.StatusNoContent)
	requireProblem(t, do(t, h, http.MethodGet, path, "", tvTestViewer), TypeNotFound)
	requireProblem(t, do(t, h, http.MethodGet, next, "", tvTestViewer), TypeInvalidCursor)

	// An all-channel allowance leaves only personal channels to watch
	// when no server channels exist. The capability follows the lineup
	// each client can actually request.
	mustExec(t, pool, `INSERT INTO server_settings(key,value) VALUES ('tv.access_mode','restricted') ON CONFLICT(key) DO UPDATE SET value='restricted'`)
	mustExec(t, pool, `INSERT INTO tv_access_allowances(user_id,profile_id,target) VALUES (1,'p-owner','all')`)
	for _, client := range []struct {
		headers map[string]string
		allowed bool
	}{{tvTestViewer, true}, {grant, false}} {
		var doc TVCapabilities
		decodeBody(t, send(http.MethodGet, Prefix+"/tv/capabilities", "", client.headers, http.StatusOK).Body, &doc)
		if doc.Allowed == nil || *doc.Allowed != client.allowed {
			t.Errorf("empty server lineup: want allowed=%t, got %+v", client.allowed, doc.Capability)
		}
	}
	mustExec(t, pool, `UPDATE server_settings SET value='false' WHERE key='tv.personal_channels_enabled'`)
	if c := capabilities(h, memberToken); c != nil {
		t.Fatalf("personal channels still advertised after disabling them: %+v", c)
	}
	requireProblem(t, do(t, h, http.MethodGet, root, "", tvTestViewer), TypeNotPermitted)
}
