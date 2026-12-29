package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/activitylog"
	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/auditmutation/audittest"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/tv"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// guideRoutes is the complete listener over a real database with the guide
// part in it, a live channel whose guide id the document knows, and two
// API keys of one administrator: one with every scope and one with the
// refresh scope alone.
type guideRoutes struct {
	t                 *testing.T
	pool              *pgxpool.Pool
	server            *httptest.Server
	dir, prefix       string
	channelID         string
	full, refreshOnly string
}

// guideRouteFile is the guide document's place in the import directory;
// no answer may carry it.
const guideRouteFile = "provider-account-7/guide.xml"

// newGuideRoutes builds the server. The import directory is set before the
// router is, since the guide part reads it when it is built.
//
//nolint:misspell // the format names a program's element "programme"
func newGuideRoutes(t *testing.T) *guideRoutes {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	g := &guideRoutes{t: t, pool: pool, dir: t.TempDir(), prefix: fmt.Sprintf("guide-route-%d-", time.Now().UnixNano())}
	if err := os.MkdirAll(filepath.Dir(filepath.Join(g.dir, guideRouteFile)), 0o700); err != nil {
		t.Fatal(err)
	}
	hour := time.Now().UTC().Truncate(time.Hour)
	var doc strings.Builder
	doc.WriteString(`<?xml version="1.0"?><tv>`)
	for i := range 3 {
		fmt.Fprintf(&doc, `<channel id="ch%d.example"><display-name>Channel %d</display-name></channel>`, i, i)
	}
	for i := range 3 {
		fmt.Fprintf(&doc, `<programme start="%s +0000" stop="%s +0000" channel="ch%d.example"><title>Show %d</title></programme>`,
			hour.Format("20060102150405"), hour.Add(time.Hour).Format("20060102150405"), i, i)
	}
	doc.WriteString(`</tv>`)
	if err := os.WriteFile(filepath.Join(g.dir, guideRouteFile), []byte(doc.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(livetv.ImportDirEnv, g.dir)

	cfg, err := config.LoadFromDB(map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	// Signs the channel list's cursors.
	cfg.Auth.JWTSecret = "guide-route-test-signing-secret-of-enough-length"
	cipher, err := secret.New(bytes.Repeat([]byte{3}, secret.MinMasterKeyLen))
	if err != nil {
		t.Fatal(err)
	}
	g.server = httptest.NewServer(NewRouter(Dependencies{Config: cfg, AppContext: t.Context(), DB: pool, SecretCipher: cipher,
		ClientIPResolver: clientip.NewResolver(nil), NodeID: "guide-route-test", PublicURL: "https://silo.example.test",
		UserStoreProvider: pgstore.NewPostgresProvider(pool), ActivityLogWriter: discardRequestLog{}}))
	t.Cleanup(g.server.Close)

	var adminID int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'admin') RETURNING id`, g.prefix+"admin").Scan(&adminID); err != nil {
		t.Fatal(err)
	}
	sourceID := g.prefix + "playlist"
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tv_sources WHERE id = $1`, sourceID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM tv_epg_sources WHERE starts_with(name, $1)`, g.prefix)
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, adminID)
	})
	keys := auth.NewAPIKeyRepository(pool)
	full, err := keys.Create(ctx, adminID, "full", nil)
	if err != nil {
		t.Fatal(err)
	}
	refreshOnly, err := keys.Create(ctx, adminID, "refresh", []string{auth.ScopeAdminTVRefresh})
	if err != nil {
		t.Fatal(err)
	}
	g.full, g.refreshOnly = full.Key, refreshOnly.Key
	g.channelID = g.prefix + "one"
	if _, err := pool.Exec(ctx, `INSERT INTO tv_sources (id, kind, name) VALUES ($1, 'playlist', $1)`, sourceID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO tv_channels (id, source_id, source_channel_id, name, guide_id) VALUES ($1, $2, $1, 'One', 'ch1.example')`,
		g.channelID, sourceID); err != nil {
		t.Fatal(err)
	}
	return g
}

// discardRequestLog takes the request log's entries and keeps none: with
// it the router records the domain audit rows a write makes, as a server
// does.
type discardRequestLog struct{}

func (discardRequestLog) Write(activitylog.LogEntry) {}
func (discardRequestLog) Close() error               { return nil }

type answer struct {
	status int
	header http.Header
	body   []byte
}

// send makes one request with a key and checks that its answer does not
// carry the document's location.
func (g *guideRoutes) send(key, method, path, body string, headers ...string) answer {
	g.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, g.server.URL+"/api/v2"+path, strings.NewReader(body))
	if err != nil {
		g.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := g.server.Client().Do(req)
	if err != nil {
		g.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	// The file a source is read from is named, as address_file and, when it is
	// not there, as missing_file; nowhere else.
	named := strings.NewReplacer(`"missing_file":"`+guideRouteFile+`"`, "", `"address_file":"`+guideRouteFile+`"`, "")
	if strings.Contains(named.Replace(string(raw)), "provider-account-7") {
		g.t.Errorf("%s %s answers the location: %s", method, path, raw)
	}
	return answer{status: resp.StatusCode, header: resp.Header, body: raw}
}

func (g *guideRoutes) decode(a answer, into any) {
	g.t.Helper()
	if err := json.Unmarshal(a.body, into); err != nil {
		g.t.Fatalf("decode %s: %v", a.body, err)
	}
}

// create adds the guide source reading the document.
func (g *guideRoutes) create() guideSourceAnswer {
	g.t.Helper()
	created := g.send(g.full, http.MethodPost, "/admin/tv/guide-sources", `{"name":"`+g.prefix+`guide","file":"`+guideRouteFile+`"}`)
	var source guideSourceAnswer
	g.decode(created, &source)
	if created.status != http.StatusCreated || source.Enabled || source.ID == "" {
		g.t.Fatalf("create = %d %s", created.status, created.body)
	}
	return source
}

// refresh asks for a refresh through its route and reads the job through
// the job route until it has finished.
func (g *guideRoutes) refresh(key, sourceID string) map[string]any {
	g.t.Helper()
	started := g.send(key, http.MethodPost, "/admin/tv/guide-sources/"+sourceID+"/refresh", "")
	var job map[string]any
	g.decode(started, &job)
	if started.status != http.StatusAccepted || job["kind"] != "guide_refresh" {
		g.t.Fatalf("refresh = %d %s", started.status, started.body)
	}
	id, _ := job["id"].(string)
	deadline := time.After(20 * time.Second)
	for job["state"] == "queued" || job["state"] == "running" {
		select {
		case <-deadline:
			g.t.Fatalf("job still %v", job["state"])
		case <-time.After(10 * time.Millisecond):
		}
		read := g.send(key, http.MethodGet, "/admin/tv/jobs/"+id, "")
		if read.status != http.StatusOK {
			g.t.Fatalf("job read = %d %s", read.status, read.body)
		}
		g.decode(read, &job)
	}
	return job
}

type guideSourceAnswer struct {
	ID, Status   string
	StatusCode   string `json:"status_code"`
	Enabled      bool
	ChannelCount int `json:"channel_count"`
}

// TestAdminTVGuideRoutesThroughTheRouterDB drives the guide part through
// the complete listener on a real database: a guide source made from a
// file in the import directory, refreshed through its route and read back
// through the job route until done, its program in the guide, and its
// channels listed a page at a time on signed cursors.
func TestAdminTVGuideRoutesThroughTheRouterDB(t *testing.T) {
	g := newGuideRoutes(t)
	source := g.create()
	if job := g.refresh(g.full, source.ID); job["state"] != "succeeded" {
		t.Fatalf("job = %v", job)
	}
	read := g.send(g.full, http.MethodGet, "/admin/tv/guide-sources/"+source.ID, "")
	g.decode(read, &source)
	if source.Status != "ok" || source.ChannelCount != 3 {
		t.Errorf("after refresh = %s", read.body)
	}
	var title string
	if err := g.pool.QueryRow(context.Background(), `SELECT title FROM tv_epg_programs WHERE channel_id = $1 AND origin = 'xmltv'`, g.channelID).
		Scan(&title); err != nil || title != "Show 1" {
		t.Errorf("the channel's program = %q, %v", title, err)
	}
	var listed []string
	path := "/admin/tv/guide-sources/" + source.ID + "/channels?limit=2"
	for range 3 {
		var page struct {
			Items []struct{ Key string }
			Page  struct {
				NextCursor string `json:"next_cursor"`
			}
		}
		g.decode(g.send(g.full, http.MethodGet, path, ""), &page)
		for _, item := range page.Items {
			listed = append(listed, item.Key)
		}
		if page.Page.NextCursor == "" {
			break
		}
		path = "/admin/tv/guide-sources/" + source.ID + "/channels?limit=2&cursor=" + page.Page.NextCursor
	}
	if strings.Join(listed, ",") != "ch0.example,ch1.example,ch2.example" {
		t.Errorf("listed %v", listed)
	}
}

// TestAdminTVGuideWritesThroughTheRouterDB drives the rest: a channel's
// mapping set under the channel's validator and refused at an old one, the
// refresh-only key admitted to refresh and job reads and to nothing else, a
// refresh that fails with its code, and the source deleted under its
// validator.
func TestAdminTVGuideWritesThroughTheRouterDB(t *testing.T) {
	g := newGuideRoutes(t)
	source := g.create()
	g.refresh(g.full, source.ID)

	channel := g.send(g.full, http.MethodGet, "/admin/tv/channels/"+g.channelID, "")
	mapping := g.send(g.full, http.MethodPut, "/admin/tv/channels/"+g.channelID+"/guide", `{"match":"off"}`, "If-Match", channel.header.Get("ETag"))
	var mapped struct {
		Guide struct{ Match string }
	}
	g.decode(mapping, &mapped)
	if mapping.status != http.StatusOK || mapped.Guide.Match != "off" {
		t.Errorf("mapping = %d %s", mapping.status, mapping.body)
	}
	stale := g.send(g.full, http.MethodPut, "/admin/tv/channels/"+g.channelID+"/guide", `{"match":"auto"}`, "If-Match", channel.header.Get("ETag"))
	if stale.status != http.StatusPreconditionFailed {
		t.Errorf("a mapping at the old validator = %d %s", stale.status, stale.body)
	}

	if job := g.refresh(g.refreshOnly, source.ID); job["state"] != "succeeded" {
		t.Errorf("the refresh key's job = %v", job)
	}
	if denied := g.send(g.refreshOnly, http.MethodGet, "/admin/tv/guide-sources", ""); denied.status != http.StatusForbidden {
		t.Errorf("the refresh key listing sources = %d", denied.status)
	}
	if err := os.Remove(filepath.Join(g.dir, guideRouteFile)); err != nil {
		t.Fatal(err)
	}
	if job := g.refresh(g.full, source.ID); job["state"] != "failed" || job["failure"] != livetv.FailureFileNotFound {
		t.Errorf("a refresh of a missing file = %v", job)
	}
	read := g.send(g.full, http.MethodGet, "/admin/tv/guide-sources/"+source.ID, "")
	g.decode(read, &source)
	if source.Status != "failed" || source.StatusCode != livetv.FailureFileNotFound || !strings.Contains(string(read.body), `"missing_file":"`+guideRouteFile+`"`) {
		t.Errorf("after a failed refresh = %s", read.body)
	}
	renamed := g.send(g.full, http.MethodPatch, "/admin/tv/guide-sources/"+source.ID, `{"name":"`+g.prefix+`renamed"}`, "If-Match", read.header.Get("ETag"))
	if renamed.status != http.StatusOK {
		t.Fatalf("rename = %d %s", renamed.status, renamed.body)
	}
	if deleted := g.send(g.full, http.MethodDelete, "/admin/tv/guide-sources/"+source.ID, "", "If-Match", renamed.header.Get("ETag")); deleted.status != http.StatusNoContent {
		t.Errorf("delete = %d %s", deleted.status, deleted.body)
	}
	if gone := g.send(g.full, http.MethodGet, "/admin/tv/guide-sources/"+source.ID, ""); gone.status != http.StatusNotFound {
		t.Errorf("read after delete = %d", gone.status)
	}
	// Each write an administrator made is audited, and no row holds the
	// location.
	created := audittest.One(t, g.pool, auditmutation.ActionTVGuideSourceCreated, auditmutation.TargetTVGuideSource, source.ID)
	edited := audittest.One(t, g.pool, auditmutation.ActionTVGuideSourceUpdated, auditmutation.TargetTVGuideSource, source.ID)
	deleted := audittest.One(t, g.pool, auditmutation.ActionTVGuideSourceDeleted, auditmutation.TargetTVGuideSource, source.ID)
	if audittest.Value(created.Change(t, "name").After) != `"`+g.prefix+`guide"` || audittest.Value(edited.Change(t, "name").After) != `"`+g.prefix+`renamed"` ||
		deleted.StatusCode != http.StatusNoContent {
		t.Errorf("audit rows: created %+v, edited %+v, deleted %+v", created.Changes, edited.Changes, deleted)
	}
	if mapping := audittest.One(t, g.pool, auditmutation.ActionTVChannelUpdated, auditmutation.TargetTVChannel, g.channelID); audittest.Value(mapping.Change(t, "guide_match").After) != `"off"` {
		t.Errorf("the mapping's audit row = %+v", mapping.Changes)
	}
	if n := g.count(`SELECT count(*) FROM activity_log a WHERE row_to_json(a)::text LIKE '%' || $1 || '%' AND row_to_json(a)::text LIKE '%provider-account-7%'`, source.ID); n != 0 {
		t.Errorf("%d audit rows hold the location", n)
	}
}

// TestOneGuideSourceTooManyIsAConflictDB pins the bound on guide sources
// through the router: one past the limit answers 409.
func TestOneGuideSourceTooManyIsAConflictDB(t *testing.T) {
	g := newGuideRoutes(t)
	existing := g.count(`SELECT count(*) FROM tv_epg_sources`)
	for i := existing; i < tv.DefaultSettings().MaxGuideSources; i++ {
		if _, err := g.pool.Exec(context.Background(), `INSERT INTO tv_epg_sources (id, name) VALUES ($1, $1)`, fmt.Sprintf("%sfill-%d", g.prefix, i)); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = g.pool.Exec(context.Background(), `DELETE FROM tv_epg_sources WHERE starts_with(id, $1)`, g.prefix+"fill-")
	})
	extra := g.send(g.full, http.MethodPost, "/admin/tv/guide-sources", `{"name":"`+g.prefix+`extra","file":"`+guideRouteFile+`"}`)
	if extra.status != http.StatusConflict {
		t.Errorf("a guide source past the limit = %d %s; want 409", extra.status, extra.body)
	}
}

func (g *guideRoutes) count(query string, args ...any) int {
	g.t.Helper()
	var n int
	if err := g.pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		g.t.Fatalf("%s: %v", query, err)
	}
	return n
}
