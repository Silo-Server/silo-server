package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/activitylog"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/tv"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// sourcesRouter is the complete listener over the test database, with the
// sources part built and started, an administrator's API key, and every log
// line the server writes kept.
type sourcesRouter struct {
	t      *testing.T
	pool   *pgxpool.Pool
	server *httptest.Server
	key    string
	prefix string
	logs   *syncBuffer
	// requests are the request log's entries, as JSON; jobs are the raw
	// answers of the job route.
	requests *syncBuffer
	jobs     strings.Builder
	core     *liveTV
}

// requestLog keeps the request log's entries.
type requestLog struct{ out *syncBuffer }

func (l requestLog) Write(entry activitylog.LogEntry) {
	raw, _ := json.Marshal(entry)
	_, _ = l.out.Write(raw)
}
func (requestLog) Close() error { return nil }

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newSourcesRouter(t *testing.T, importDir string) *sourcesRouter {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	logs := &syncBuffer{}
	saved := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(saved) })
	t.Setenv(livetv.ImportDirEnv, importDir)

	cfg, err := config.LoadFromDB(map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := secret.New(bytes.Repeat([]byte{7}, secret.MinMasterKeyLen))
	if err != nil {
		t.Fatal(err)
	}
	r := &sourcesRouter{t: t, pool: pool, logs: logs, requests: &syncBuffer{}, prefix: fmt.Sprintf("tv-sources-%d-", time.Now().UnixNano())}
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	r.key = "sa_" + hex.EncodeToString(raw[:])
	var userID int
	if err := pool.QueryRow(t.Context(), `INSERT INTO users (username, email, password_hash, role) VALUES ($1, $2, 'x', 'admin') RETURNING id`,
		r.prefix+"admin", r.prefix+"admin@example.invalid").Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `INSERT INTO api_keys (user_id, label, key_hash, revision) VALUES ($1, 'tv', $2, 1)`,
		userID, auth.HashLinkToken(r.key)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM tv_sources WHERE starts_with(name, $1)`, r.prefix)
		_, _ = pool.Exec(ctx, `DELETE FROM activity_log WHERE user_id = $1`, userID)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
	})
	app, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	r.server = httptest.NewServer(NewRouter(Dependencies{Config: cfg, AppContext: app, DB: pool, SecretCipher: cipher,
		ClientIPResolver: clientip.NewResolver(nil), NodeID: "tv-sources-test", PublicURL: "https://silo.example.test",
		UserStoreProvider: pgstore.NewPostgresProvider(pool), ActivityLogWriter: requestLog{out: r.requests}}))
	t.Cleanup(r.server.Close)
	liveTVProcess.Lock()
	r.core = liveTVOfProcess
	liveTVProcess.Unlock()
	if r.core == nil || r.core.SourceAdmin == nil {
		t.Fatal("the sources part is not in the build")
	}
	return r
}

// do sends a request and answers its status, body and validator.
func (r *sourcesRouter) do(method, path, ifMatch string, body any) (int, []byte, string) {
	r.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			r.t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(r.t.Context(), method, r.server.URL+"/api/v2/admin/tv"+path, reader)
	if err != nil {
		r.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+r.key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	resp, err := r.server.Client().Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out, resp.Header.Get("ETag")
}

func (r *sourcesRouter) must(status int, method, path, ifMatch string, body, into any) string {
	r.t.Helper()
	got, raw, etag := r.do(method, path, ifMatch, body)
	if got != status {
		r.t.Fatalf("%s %s: %d, want %d: %s", method, path, got, status, raw)
	}
	if into != nil {
		if err := json.Unmarshal(raw, into); err != nil {
			r.t.Fatalf("%s %s: %v: %s", method, path, err, raw)
		}
	}
	return etag
}

type sourceBody struct {
	ID            string `json:"id"`
	ETag          string `json:"etag"`
	Enabled       bool   `json:"enabled"`
	ConfigPresent bool   `json:"config_present"`
	Status        string `json:"status"`
	StatusCode    string `json:"status_code"`
	ChannelCount  int    `json:"channel_count"`
	PresentCount  int    `json:"present_count"`
}

type jobBody struct {
	ID      string `json:"id"`
	State   string `json:"state"`
	Failure string `json:"failure"`
	Refresh *struct {
		Added, Updated, Absent, Unchanged int
	} `json:"refresh"`
}

// waitJob polls a job until it has finished.
func (r *sourcesRouter) waitJob(id string) jobBody {
	r.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		var job jobBody
		status, raw, _ := r.do(http.MethodGet, "/jobs/"+id, "", nil)
		r.jobs.Write(raw)
		if status != http.StatusOK || json.Unmarshal(raw, &job) != nil {
			r.t.Fatalf("job %s: %d %s", id, status, raw)
		}
		if job.State == string(livetv.JobSucceeded) || job.State == string(livetv.JobFailed) {
			return job
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("job %s still %s", id, job.State)
		}
		time.Sleep(50 * time.Millisecond) //nolint:forbidigo // polls the job route, the observable state
	}
}

// writePlaylist writes a synthetic playlist of five channels, one listed
// twice, into dir as list.txt.
func writePlaylist(t *testing.T, dir string) {
	t.Helper()
	var doc strings.Builder
	doc.WriteString("#EXTM3U\n")
	for i := 1; i <= 5; i++ {
		fmt.Fprintf(&doc, "#EXTINF:-1 tvg-id=\"g%d\" tvg-chno=\"%d\" group-title=\"Synthetic\",Synthetic %d\nhttp://streams.example/u/p/%d.ts\n", i, i, i, i)
	}
	doc.WriteString("#EXTINF:-1,Twice\nhttp://streams.example/u/p/3.ts\n")
	if err := os.WriteFile(filepath.Join(dir, "list.txt"), []byte(doc.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

// queryStrings answers the first column of every row.
func (r *sourcesRouter) queryStrings(query string, args ...any) []string {
	r.t.Helper()
	rows, err := r.pool.Query(r.t.Context(), query, args...)
	if err != nil {
		r.t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		r.t.Fatal(err)
	}
	return out
}

// createAndRefresh creates a playlist source, refreshes it through the job
// route and answers it as it is then.
func (r *sourcesRouter) createAndRefresh(name string, playlist map[string]any) sourceBody {
	r.t.Helper()
	var src sourceBody
	r.must(http.StatusCreated, http.MethodPost, "/sources", "", map[string]any{"kind": "playlist", "name": r.prefix + name, "playlist": playlist}, &src)
	if src.Enabled || !src.ConfigPresent || src.Status != "never_refreshed" {
		r.t.Errorf("created %+v: off, with an address, never refreshed", src)
	}
	var job jobBody
	r.must(http.StatusAccepted, http.MethodPost, "/sources/"+src.ID+"/refresh", "", nil, &job)
	if job = r.waitJob(job.ID); job.State != "succeeded" {
		r.t.Fatalf("refresh job %+v", job)
	}
	r.must(http.StatusOK, http.MethodGet, "/sources/"+src.ID, "", nil, &src)
	return src
}

type testBody struct {
	OK           bool   `json:"ok"`
	Failure      string `json:"failure"`
	ChannelCount int    `json:"channel_count"`
	Rejected     []struct {
		Reason string `json:"reason"`
		Count  int    `json:"count"`
	} `json:"rejected"`
}

type channelsBody struct {
	Items []struct {
		ChannelID string `json:"channel_id"`
		ETag      string `json:"etag"`
		Name      string `json:"name"`
		Enabled   bool   `json:"enabled"`
		Present   bool   `json:"present"`
		GuideID   string `json:"guide_id"`
		Guide     struct {
			Match              string `json:"match"`
			PlaceholderSeconds int    `json:"placeholder_seconds"`
		} `json:"guide"`
	} `json:"items"`
}

// TestAdminTVSourceRoutesEndToEndDB drives a playlist source through the
// complete listener: a draft test, create, a stored test, a refresh through
// the job route, the channel list with each channel's guide mapping, and a
// channel edit through the lineup routes that the next refresh keeps.
func TestAdminTVSourceRoutesEndToEndDB(t *testing.T) {
	dir := t.TempDir()
	writePlaylist(t, dir)
	r := newSourcesRouter(t, dir)

	var test testBody
	r.must(http.StatusOK, http.MethodPost, "/sources/test", "", map[string]any{"kind": "playlist", "playlist": map[string]any{"file": "list.txt"}}, &test)
	if !test.OK || test.ChannelCount != 5 || len(test.Rejected) != 1 || test.Rejected[0].Reason != "duplicate" {
		t.Errorf("draft test %+v", test)
	}
	src := r.createAndRefresh("list", map[string]any{"file": "list.txt"})
	r.must(http.StatusOK, http.MethodPost, "/sources/"+src.ID+"/test", "", nil, &test)
	if !test.OK || test.ChannelCount != 5 {
		t.Errorf("stored test %+v", test)
	}

	var channels channelsBody
	r.must(http.StatusOK, http.MethodGet, "/sources/"+src.ID+"/channels", "", nil, &channels)
	if len(channels.Items) != 5 {
		t.Fatalf("channels %+v", channels)
	}
	first := channels.Items[0]
	if first.Enabled || !first.Present || first.GuideID == "" || first.Guide.Match != "none" ||
		first.Guide.PlaceholderSeconds != 3600 {
		t.Errorf("channel %+v", first)
	}

	// A live channel is a channel, added turned off: the lineup routes
	// rename it and turn it on, and the next refresh keeps both.
	r.must(http.StatusOK, http.MethodPatch, "/channels/"+first.ChannelID, first.ETag, map[string]any{"name": "Renamed", "enabled": true}, nil)
	var job jobBody
	r.must(http.StatusAccepted, http.MethodPost, "/sources/"+src.ID+"/refresh", "", nil, &job)
	if job = r.waitJob(job.ID); job.State != "succeeded" || job.Refresh == nil || job.Refresh.Updated != 0 || job.Refresh.Unchanged != 5 {
		t.Fatalf("second refresh %+v", job)
	}
	r.must(http.StatusOK, http.MethodGet, "/sources/"+src.ID+"/channels", "", nil, &channels)
	for _, c := range channels.Items {
		if c.ChannelID == first.ChannelID && (c.Name != "Renamed" || !c.Enabled) {
			t.Errorf("an administrator's edits survive a refresh: %+v", c)
		}
	}
}

// TestAdminTVSourceEnableAndDeleteDB turns a refreshed source on, refuses
// stale and out-of-bound edits, deletes it, and reads what the database
// holds after: no channel, no address, and one audit row a write.
func TestAdminTVSourceEnableAndDeleteDB(t *testing.T) {
	dir := t.TempDir()
	writePlaylist(t, dir)
	r := newSourcesRouter(t, dir)
	src := r.createAndRefresh("list", map[string]any{"file": "list.txt"})

	var on sourceBody
	r.must(http.StatusOK, http.MethodPatch, "/sources/"+src.ID, src.ETag, map[string]any{"enabled": true}, &on)
	if !on.Enabled || on.Status != "ok" || on.ChannelCount != 5 || on.PresentCount != 5 {
		t.Errorf("enabled %+v", on)
	}
	if status, _, _ := r.do(http.MethodPatch, "/sources/"+src.ID, src.ETag, map[string]any{"enabled": false}); status != http.StatusPreconditionFailed {
		t.Errorf("an edit with an old validator: %d", status)
	}
	if status, _, _ := r.do(http.MethodPatch, "/sources/"+src.ID, on.ETag, map[string]any{"stream_limit": 99}); status != http.StatusUnprocessableEntity {
		t.Errorf("a stream limit past the bound: %d", status)
	}
	channelIDs := r.queryStrings(`SELECT id FROM tv_channels WHERE source_id = $1`, src.ID)

	r.must(http.StatusNoContent, http.MethodDelete, "/sources/"+src.ID, on.ETag, nil, nil)
	if status, _, _ := r.do(http.MethodGet, "/sources/"+src.ID, "", nil); status != http.StatusNotFound {
		t.Errorf("the deleted source answers %d", status)
	}
	if len(channelIDs) != 5 {
		t.Fatalf("%d channels before the delete", len(channelIDs))
	}
	left := r.queryStrings(`SELECT 'channel' FROM tv_channels WHERE id = ANY($1)
		UNION ALL SELECT 'address' FROM tv_channel_locators WHERE channel_id = ANY($1)
		UNION ALL SELECT 'source' FROM tv_sources WHERE id = $2`, channelIDs, src.ID)
	if len(left) != 0 {
		t.Errorf("rows left after the delete: %v", left)
	}
	actions := r.queryStrings(`SELECT action FROM activity_log WHERE target_type = 'tv_source' AND target_id = $1 ORDER BY id`, src.ID)
	if strings.Join(actions, ",") != "tv_source.created,tv_source.updated,tv_source.deleted" {
		t.Errorf("audit rows %v", actions)
	}
}

// secretParts are the pieces of the addresses the redaction tests send:
// none of them may appear anywhere the server writes or answers.
// The port is matched with its colon and slash: as bare digits it can turn
// up inside a row id or a duration in a log line.
var secretParts = []string{"acctuser", "acctpass", "tokenvalue", "headervalue", ":8123/", "10.9.8.7"}

// addressOrigins is the one field of an answer that says where a source is:
// a scheme, a host and a port, and nothing after them.
var addressOrigins = regexp.MustCompile(`"address_origin":"https?://[^/"?#@]+"`)

func (r *sourcesRouter) leaks(where, text string) {
	r.t.Helper()
	for _, part := range secretParts {
		if strings.Contains(text, part) {
			r.t.Errorf("%s holds %q", where, part)
		}
	}
}

// assertNoLeaks reads every place the server writes for the parts of an
// address: the answers given, its log, the request log, the audit rows and
// what it stored.
func (r *sourcesRouter) assertNoLeaks(answers string) {
	r.t.Helper()
	r.leaks("an answer", addressOrigins.ReplaceAllString(answers, ""))
	r.leaks("a job answer", r.jobs.String())
	r.leaks("the server's log", r.logs.String())
	r.leaks("the request log", r.requests.String())
	if r.requests.String() == "" {
		r.t.Errorf("the request log was not written, so it was not checked")
	}
	audit := r.queryStrings(`SELECT path || changes::text FROM activity_log WHERE target_type = 'tv_source' AND target_id IN
		(SELECT id FROM tv_sources WHERE starts_with(name, $1))`, r.prefix)
	if len(audit) == 0 {
		r.t.Errorf("no audit rows were written, so none was checked")
	}
	r.leaks("an audit row", strings.Join(audit, " "))
	stored := r.queryStrings(`SELECT s.config_ciphertext || coalesce(string_agg(l.locator_ciphertext || l.logo_ciphertext, ''), '')
		FROM tv_sources s LEFT JOIN tv_channels c ON c.source_id = s.id LEFT JOIN tv_channel_locators l ON l.channel_id = c.id
		WHERE starts_with(s.name, $1) GROUP BY s.config_ciphertext`, r.prefix)
	r.leaks("a stored row", strings.Join(stored, " "))
}

// TestFailedFetchRevealsNoAddressDB is half of the source part's redaction
// gate: a test and a refresh of a source that cannot be read, one by name
// and one by a blocked address, reveal no part of either address in an
// answer, a job, a source's status, an audit row or a log line.
func TestFailedFetchRevealsNoAddressDB(t *testing.T) {
	r := newSourcesRouter(t, t.TempDir())
	var answers strings.Builder
	keep := func(status int, body []byte, _ string) (int, []byte) {
		answers.Write(body)
		return status, body
	}
	for name, tc := range map[string]struct {
		playlist map[string]any
		failure  string
	}{
		"unreachable": {map[string]any{"url": "http://acctuser-host.invalid:8123/get.php?username=acctuser&password=acctpass&token=tokenvalue",
			"headers": map[string]string{"X-Key": "headervalue"}}, livetv.FailureUnreachable},
		// A name that resolves to loopback: saved, since a name is judged
		// when resolved, and refused at every fetch.
		"blocked": {map[string]any{"url": "http://localhost:8123/acctuser/acctpass/list"}, livetv.FailureBlockedAddress},
	} {
		var test testBody
		_, raw := keep(r.do(http.MethodPost, "/sources/test", "", map[string]any{"kind": "playlist", "playlist": tc.playlist}))
		if json.Unmarshal(raw, &test) != nil || test.OK || test.Failure != tc.failure {
			t.Errorf("%s draft test: %s", name, raw)
		}
		var src sourceBody
		status, raw := keep(r.do(http.MethodPost, "/sources", "", map[string]any{"kind": "playlist", "name": r.prefix + name, "playlist": tc.playlist}))
		if status != http.StatusCreated || json.Unmarshal(raw, &src) != nil {
			t.Fatalf("%s create: %d %s", name, status, raw)
		}
		var job jobBody
		_, raw = keep(r.do(http.MethodPost, "/sources/"+src.ID+"/refresh", "", nil))
		_ = json.Unmarshal(raw, &job)
		if job = r.waitJob(job.ID); job.State != "failed" || job.Failure != tc.failure {
			t.Errorf("%s refresh: %+v", name, job)
		}
		_, raw = keep(r.do(http.MethodGet, "/sources/"+src.ID, "", nil))
		if json.Unmarshal(raw, &src) != nil || src.Status != "failed" || src.StatusCode != tc.failure {
			t.Errorf("%s source after refresh: %s", name, raw)
		}
		keep(r.do(http.MethodPost, "/sources/"+src.ID+"/test", "", nil))
		keep(r.do(http.MethodGet, "/sources", "", nil))
		keep(r.do(http.MethodPatch, "/sources/"+src.ID, src.ETag, map[string]any{"playlist": tc.playlist}))
	}
	// A private address literal without allow_private is refused at save
	// and at a draft test, naming the field and not the address.
	literal := map[string]any{"url": "http://10.9.8.7/acctuser/acctpass/list"}
	for path, body := range map[string]map[string]any{
		"/sources":      {"kind": "playlist", "name": r.prefix + "literal", "playlist": literal},
		"/sources/test": {"kind": "playlist", "playlist": literal},
	} {
		status, raw := keep(r.do(http.MethodPost, path, "", body))
		if status != http.StatusUnprocessableEntity || !strings.Contains(string(raw), "playlist.url") {
			t.Errorf("POST %s with a private literal: %d %s", path, status, raw)
		}
	}
	if !strings.Contains(r.logs.String(), "a live source could not be read") {
		t.Errorf("the failed refreshes were not logged, so the log was not checked")
	}
	r.assertNoLeaks(answers.String())
}

// TestFailedOpenRevealsNoAddressDB is the other half: a channel whose
// stream cannot be reached is opened through the adapter and through the
// feeder, and neither error nor any log line holds a part of its address.
func TestFailedOpenRevealsNoAddressDB(t *testing.T) {
	dir := t.TempDir()
	doc := "#EXTM3U\n#EXTINF:-1,Unreachable\nhttp://acctuser-host.invalid:8123/live/acctuser/acctpass/1042.ts?token=tokenvalue\n"
	if err := os.WriteFile(filepath.Join(dir, "list.txt"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	r := newSourcesRouter(t, dir)
	src := r.createAndRefresh("file", map[string]any{"file": "list.txt"})
	channels, err := r.core.Sources.ListSourceChannels(t.Context(), src.ID)
	if err != nil || len(channels) != 1 {
		t.Fatalf("channels %v %v", channels, err)
	}
	config, generation, err := r.core.Sources.Config(t.Context(), src.ID)
	if err != nil {
		t.Fatal(err)
	}
	locator, _, err := r.core.Sources.Locator(t.Context(), channels[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	adapter, _ := r.core.Adapters.Adapter(tv.SourceKindPlaylist)
	_, openErr := adapter.Open(t.Context(), livetv.SourceRef{ID: src.ID, ConfigGeneration: generation}, config, locator)
	if openErr == nil {
		t.Fatal("an open of an unreachable address succeeded")
	}
	r.leaks("the open's error", fmt.Sprintf("%v %+v %#v", openErr, openErr, openErr))
	// Long enough for the feed's first open and its first redial, one
	// second later.
	feedCtx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
	defer cancel()
	target := livetv.FeedTarget{Source: livetv.SourceRef{ID: src.ID, ConfigGeneration: generation}, Kind: tv.SourceKindPlaylist, ChannelID: channels[0].ID}
	if feedErr := r.core.Feeder.Feed(feedCtx, target, discardBlocks{}, nil); feedErr != nil {
		r.leaks("the feed's error", fmt.Sprintf("%v %+v %#v", feedErr, feedErr, feedErr))
	}
	r.assertNoLeaks("")
}

type discardBlocks struct{}

func (discardBlocks) WriteBlocks([]byte) error { return nil }

// Turning live channels on reads back the addresses of a restored source at
// once, through the part's OnLiveEnabled registration, without waiting for
// the scheduled pass.
func TestTurningLiveOnRestoresAddressesDB(t *testing.T) {
	dir := t.TempDir()
	writePlaylist(t, dir)
	r := newSourcesRouter(t, dir)
	src := r.createAndRefresh("restored", map[string]any{"file": "list.txt"})
	r.must(http.StatusOK, http.MethodPatch, "/sources/"+src.ID, src.ETag, map[string]any{"enabled": true}, nil)
	if _, err := r.pool.Exec(t.Context(), `DELETE FROM tv_channel_locators WHERE channel_id IN (SELECT id FROM tv_channels WHERE source_id = $1)`, src.ID); err != nil {
		t.Fatal(err)
	}
	r.core.liveTurnedOn(t.Context())
	deadline := time.Now().Add(10 * time.Second)
	for {
		missing, err := r.core.Sources.MissingLocators(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(missing, src.ID) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the restored source's addresses are still missing after turning live channels on")
		}
		time.Sleep(50 * time.Millisecond) //nolint:forbidigo // polls the store, the observable state
	}
}
