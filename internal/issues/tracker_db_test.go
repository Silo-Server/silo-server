package issues

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/pluginsettings"
	"github.com/Silo-Server/silo-server/internal/secret"
)

// fakeTracker is an in-memory tracker plugin.
type fakeTracker struct {
	mu        sync.Mutex
	namespace string
	next      int
	issues    map[string]string // external id -> status
	bySilo    map[string]string // silo id -> external id
	gone      map[string]bool
	creates   int
	pushes    int
	token     string // the secret setting the last Validate carried
	// uninstalled makes the plugin unavailable; onFind runs during FindIssue.
	uninstalled bool
	onFind      func()
	// onPost runs once, at the start of the next PostMessage; onCreate
	// likewise for CreateIssue.
	onPost   func()
	onCreate func()
	// failPush makes SetIssueStatus time out without changing anything;
	// unsupportedCategory is a category CreateIssue can't take; idSuffix
	// ends every new external id.
	failPush            bool
	failFind            bool
	failPost            bool
	unsupportedCategory string
	idSuffix            string
	// relays declares relays_messages; categories the categories taken.
	relays     bool
	categories []string
	messages   map[string][]*pluginv1.TrackerInboundMessage // external id -> messages
	posted     []*pluginv1.TrackerMessage
	// generations makes the tracker record status generations and report
	// them; loseAnswer applies a status change and then fails its answer.
	generations bool
	loseAnswer  bool
	gens        map[string]int64
	// afterPush runs, with f.mu held, once a status change is applied.
	afterPush func(externalID string)
	// keep holds issues the tracker keeps as they are: a status change for
	// one answers done and changes nothing, generation included.
	keep map[string]bool
	// notes is each issue's note for administrators. createRetry answers
	// every create "retry", with nothingFiled when set; unconfirmed and
	// versions record what each create carried.
	notes map[string]string
	// refKeyed makes CreateIssue idempotent on the filing ref alone, as the
	// SDK contract allows, rather than on the Silo issue id.
	refKeyed     bool
	byRef        map[string]string
	createRetry  bool
	createHeld   bool
	nothingFiled bool
	unconfirmed  []bool
	refs         []string
	keys         []string
	versions     []*pluginv1.TrackerVersion
}

func newFakeTracker() *fakeTracker {
	return &fakeTracker{namespace: "board-a", issues: map[string]string{}, bySilo: map[string]string{}, gone: map[string]bool{}}
}

func (f *fakeTracker) info() TrackerInfo {
	return TrackerInfo{PluginID: "example.tracker", CapabilityID: "board",
		Descriptor: &pluginv1.IssueTrackerDescriptor{ApiKeyOptional: true, BaseUrlOptional: true,
			RelaysMessages: f.relays, Categories: f.categories, ReportsStatusGenerations: f.generations},
		Fields: pluginsettings.Fields{Public: []string{"board"}, Secret: []string{"token"}}}
}

func (f *fakeTracker) Trackers(context.Context) ([]TrackerInfo, error) {
	if f.uninstalled {
		return nil, nil
	}
	return []TrackerInfo{f.info()}, nil
}
func (f *fakeTracker) Tracker(context.Context, string, string) (TrackerInfo, error) {
	if f.uninstalled {
		return TrackerInfo{}, ErrTrackerUnavailable
	}
	return f.info(), nil
}
func (f *fakeTracker) Client(context.Context, string, string) (TrackerClient, error) {
	if f.uninstalled {
		return nil, ErrTrackerUnavailable
	}
	return f, nil
}

// testServerID is the deployment identity filing refs derive from.
func testServerID(context.Context) (string, error) {
	return "3f2a9d5e-6b1c-4c7e-9a0d-2f4b8c1e7a35", nil
}

// fakeServers are request servers a connection can borrow from.
type fakeServers struct {
	mu      sync.Mutex
	servers map[string]BorrowedServer
	// rotateOnRead gives a server a new key and revision on every read, as
	// saves racing each read would.
	rotateOnRead bool
}

func (f *fakeServers) RequestServer(_ context.Context, id string) (BorrowedServer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	server, ok := f.servers[id]
	if !ok {
		return BorrowedServer{}, ErrNotFound
	}
	if f.rotateOnRead {
		server.Revision++
		server.APIKey = "key-" + strconv.FormatInt(server.Revision, 10)
		f.servers[id] = server
	}
	return server, nil
}

func (f *fakeServers) move(id, baseURL string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	server := f.servers[id]
	server.BaseURL = baseURL
	f.servers[id] = server
}

// rotate gives the server a new key, as a save of it does.
func (f *fakeServers) rotate(id, apiKey string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	server := f.servers[id]
	server.APIKey = apiKey
	server.Revision++
	f.servers[id] = server
}

func (f *fakeTracker) CreateIssue(_ context.Context, req *pluginv1.CreateTrackerIssueRequest) (*pluginv1.CreateTrackerIssueResponse, error) {
	if hook := f.onCreate; hook != nil {
		f.onCreate = nil
		hook()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unconfirmed = append(f.unconfirmed, req.GetIssue().GetFilingUnconfirmed())
	f.refs = append(f.refs, req.GetIssue().GetFilingRef())
	f.keys = append(f.keys, req.GetConnection().GetApiKey())
	f.versions = append(f.versions, req.GetIssue().GetVersion())
	if f.createHeld {
		return &pluginv1.CreateTrackerIssueResponse{Outcome: "held", Message: "Check the tracker.", NothingFiled: f.nothingFiled}, nil
	}
	if f.createRetry {
		return &pluginv1.CreateTrackerIssueResponse{Outcome: "retry", NothingFiled: f.nothingFiled}, nil
	}
	known, ok := f.bySilo[req.GetIssue().GetSiloIssueId()]
	if f.refKeyed {
		known, ok = f.byRef[req.GetIssue().GetFilingRef()]
	}
	if ok {
		return &pluginv1.CreateTrackerIssueResponse{Outcome: "found", ExternalId: known, Status: f.issues[known]}, nil
	}
	if !strings.Contains(req.GetIssue().GetMessage(), "Silo issue "+req.GetIssue().GetSiloIssueId()) {
		return nil, fmt.Errorf("message lacks the marker line: %q", req.GetIssue().GetMessage())
	}
	if req.GetIssue().GetCategory() == f.unsupportedCategory {
		return &pluginv1.CreateTrackerIssueResponse{Outcome: "unsupported_target"}, nil
	}
	f.creates++
	f.next++
	id := fmt.Sprintf("T-%d", f.next) + f.idSuffix
	f.issues[id], f.bySilo[req.GetIssue().GetSiloIssueId()] = "open", id
	if f.byRef == nil {
		f.byRef = map[string]string{}
	}
	f.byRef[req.GetIssue().GetFilingRef()] = id
	return &pluginv1.CreateTrackerIssueResponse{Outcome: "created", ExternalId: id, Status: "open"}, nil
}

func (f *fakeTracker) FindIssue(_ context.Context, req *pluginv1.FindTrackerIssueRequest) (*pluginv1.FindTrackerIssueResponse, error) {
	if f.onFind != nil {
		f.onFind()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failFind {
		return nil, context.DeadlineExceeded
	}
	if id, ok := f.bySilo[req.GetIssue().GetSiloIssueId()]; ok {
		return &pluginv1.FindTrackerIssueResponse{Outcome: "found", ExternalId: id, Status: f.issues[id]}, nil
	}
	return &pluginv1.FindTrackerIssueResponse{Outcome: "not_found"}, nil
}

func (f *fakeTracker) GetIssues(_ context.Context, req *pluginv1.GetTrackerIssuesRequest) (*pluginv1.GetTrackerIssuesResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &pluginv1.GetTrackerIssuesResponse{}
	for _, id := range req.GetExternalIds() {
		if f.gone[id] {
			out.States = append(out.States, &pluginv1.TrackerIssueState{ExternalId: id, Outcome: "missing"})
			continue
		}
		out.States = append(out.States, &pluginv1.TrackerIssueState{ExternalId: id, Outcome: "found", Status: f.issues[id],
			StatusGeneration: f.gens[id], Note: f.notes[id]})
	}
	return out, nil
}

func (f *fakeTracker) SetIssueStatus(_ context.Context, req *pluginv1.SetTrackerIssueStatusRequest) (*pluginv1.SetTrackerIssueStatusResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pushes++
	if f.failPush {
		return nil, context.DeadlineExceeded
	}
	if f.generations {
		if f.gens == nil {
			f.gens = map[string]int64{}
		}
		if req.GetGeneration() < f.gens[req.GetExternalId()] {
			return &pluginv1.SetTrackerIssueStatusResponse{Outcome: "done"}, nil
		}
		f.gens[req.GetExternalId()] = req.GetGeneration()
	}
	// A kept status still records the generation, as the contract asks.
	if f.keep[req.GetExternalId()] {
		if f.loseAnswer {
			return nil, context.DeadlineExceeded
		}
		return &pluginv1.SetTrackerIssueStatusResponse{Outcome: "done", Status: f.issues[req.GetExternalId()]}, nil
	}
	f.issues[req.GetExternalId()] = req.GetStatus()
	if f.afterPush != nil {
		f.afterPush(req.GetExternalId())
	}
	if f.loseAnswer {
		return nil, context.DeadlineExceeded
	}
	return &pluginv1.SetTrackerIssueStatusResponse{Outcome: "done"}, nil
}

func (f *fakeTracker) PostMessage(_ context.Context, req *pluginv1.PostTrackerMessageRequest) (*pluginv1.PostTrackerMessageResponse, error) {
	if hook := f.onPost; hook != nil {
		f.onPost = nil
		hook()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.gone[req.GetExternalId()] {
		return &pluginv1.PostTrackerMessageResponse{Outcome: "missing"}, nil
	}
	if f.failPost {
		return nil, context.DeadlineExceeded
	}
	for _, m := range f.messages[req.GetExternalId()] {
		if m.GetSiloMessageId() == req.GetMessage().GetSiloMessageId() {
			return &pluginv1.PostTrackerMessageResponse{Outcome: "found", ExternalMessageId: m.GetExternalMessageId()}, nil
		}
	}
	f.posted = append(f.posted, req.GetMessage())
	f.addMessage(req.GetExternalId(), &pluginv1.TrackerInboundMessage{SiloMessageId: req.GetMessage().GetSiloMessageId(),
		Body: req.GetMessage().GetBody()})
	return &pluginv1.PostTrackerMessageResponse{Outcome: "posted",
		ExternalMessageId: f.messages[req.GetExternalId()][len(f.messages[req.GetExternalId()])-1].GetExternalMessageId()}, nil
}

// addMessage adds a message to an issue, as the tracker's own or an echo;
// f.mu is held.
func (f *fakeTracker) addMessage(externalID string, m *pluginv1.TrackerInboundMessage) {
	if f.messages == nil {
		f.messages = map[string][]*pluginv1.TrackerInboundMessage{}
	}
	m.ExternalMessageId = fmt.Sprintf("%s-m%d", externalID, len(f.messages[externalID])+1)
	f.messages[externalID] = append(f.messages[externalID], m)
}

// reply adds a message the tracker wrote.
func (f *fakeTracker) reply(externalID, body string, reporterVisible bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.addMessage(externalID, &pluginv1.TrackerInboundMessage{Body: body, ReporterVisible: reporterVisible})
}

func (f *fakeTracker) GetMessages(_ context.Context, req *pluginv1.GetTrackerMessagesRequest) (*pluginv1.GetTrackerMessagesResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	all := f.messages[req.GetExternalId()]
	from, _ := strconv.Atoi(req.GetCursor())
	from = min(max(from, 0), len(all))
	to := min(from+int(req.GetLimit()), len(all))
	return &pluginv1.GetTrackerMessagesResponse{Outcome: "ok", Messages: all[from:to], NextCursor: strconv.Itoa(to)}, nil
}

// TestConnection quotes the secret setting back, as a careless plugin might.
func (f *fakeTracker) TestConnection(_ context.Context, req *pluginv1.TestTrackerConnectionRequest) (*pluginv1.TestTrackerConnectionResponse, error) {
	return &pluginv1.TestTrackerConnectionResponse{Ok: true,
		Message: "token " + req.GetConnection().GetConfig().GetFields()["token"].GetStringValue() + " accepted"}, nil
}

func (f *fakeTracker) Validate(_ context.Context, req *pluginv1.ValidateTrackerConnectionRequest) (*pluginv1.ValidateTrackerConnectionResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.token = req.GetConnection().GetConfig().GetFields()["token"].GetStringValue()
	return &pluginv1.ValidateTrackerConnectionResponse{TrackerNamespace: f.namespace}, nil
}

func (f *fakeTracker) set(id, status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.issues[id] = status
}

type trackerFixture struct {
	*fixture
	tracker *fakeTracker
	worker  *TrackerWorker
	connID  string
}

func newTrackerFixture(t *testing.T) *trackerFixture {
	t.Helper()
	f := newFixture(t, 1)
	tracker := newFakeTracker()
	cipher, err := secret.New(bytes.Repeat([]byte{0}, secret.MinMasterKeyLen))
	if err != nil {
		t.Fatal(err)
	}
	trackers := NewTrackers(f.svc.store, cipher, tracker, nil)
	name := "Board " + f.movieID
	conn, err := trackers.Create(t.Context(), ConnectionInput{Name: &name, PluginID: "example.tracker", CapabilityID: "board"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `UPDATE issue_settings SET active_tracker_connection_id = NULL`)
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM issue_tracker_connections WHERE id = $1`, conn.ID)
	})
	active := conn.ID
	if _, err := f.svc.UpdateSettings(t.Context(), SettingsUpdate{ActiveTrackerConnectionID: &active}, nil); err != nil {
		t.Fatal(err)
	}
	return &trackerFixture{fixture: f, tracker: tracker, worker: NewTrackerWorker(trackers, testServerID, nil), connID: conn.ID}
}

// pass runs the worker with every issue due now, as the scheduled pass would
// after the sync interval.
func (tf *trackerFixture) pass(t *testing.T) {
	t.Helper()
	if _, err := tf.pool.Exec(t.Context(), `UPDATE media_issues SET last_synced_at = NULL WHERE tracker_connection_id = $1`, tf.connID); err != nil {
		t.Fatal(err)
	}
	if _, err := tf.worker.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func (tf *trackerFixture) state(t *testing.T, id string) (status, trackerState, externalID string) {
	t.Helper()
	if err := tf.pool.QueryRow(t.Context(), `SELECT status, tracker_state, external_id FROM media_issues WHERE id = $1`, id).
		Scan(&status, &trackerState, &externalID); err != nil {
		t.Fatal(err)
	}
	return
}

func TestTrackerMirrorsStatusBothWaysDB(t *testing.T) {
	tf := newTrackerFixture(t)
	ctx := t.Context()
	a := tf.viewer(t, "a")
	view, err := tf.svc.Create(ctx, a, tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	id := view.Issue.ID
	tf.pass(t)
	_, ts, ext := tf.state(t, id)
	if ts != TrackerSent || ext == "" || tf.tracker.creates != 1 {
		t.Fatalf("after filing: state %s, external %q, creates %d", ts, ext, tf.tracker.creates)
	}

	// Dismissed in Silo: sent to the tracker as resolved, and the tracker's
	// "resolved" echo leaves it dismissed.
	if _, err := tf.svc.AdminUpdate(ctx, Admin{UserID: a.UserID}, id, StatusDismissed, nil, nil); err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	if tf.tracker.issues[ext] != "resolved" {
		t.Fatalf("tracker status = %s, want resolved", tf.tracker.issues[ext])
	}
	tf.pass(t)
	if status, _, _ := tf.state(t, id); status != StatusDismissed {
		t.Fatalf("after the echo: %s, want dismissed", status)
	}

	// Reopened in the tracker: applied in Silo, and reporters are told
	// nothing (no notice type for a reopen).
	tf.tracker.set(ext, "open")
	tf.pass(t)
	if status, _, _ := tf.state(t, id); status != StatusOpen {
		t.Fatalf("after a tracker reopen: %s, want open", status)
	}
	// Resolved in the tracker: applied, with a notice queued for the reporter.
	tf.tracker.set(ext, "resolved")
	tf.pass(t)
	if status, _, _ := tf.state(t, id); status != StatusResolved {
		t.Fatalf("after a tracker resolve: %s, want resolved", status)
	}
	var pending int
	if err := tf.pool.QueryRow(ctx, `SELECT count(*) FROM media_issue_activity WHERE issue_id = $1 AND author_kind = 'tracker' AND notify_state = 'pending'`, id).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending != 1 {
		t.Fatalf("tracker resolve notices = %d, want 1", pending)
	}
	if tf.tracker.creates != 1 {
		t.Fatalf("creates = %d, want 1", tf.tracker.creates)
	}

	// The tracker holds a copy, so withdrawing the last report keeps the
	// issue for the admin instead of orphaning the copy.
	if err := tf.svc.Withdraw(ctx, a, view.Report.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, ext := tf.state(t, id); ext == "" {
		t.Fatal("the filed issue lost its tracker link")
	}
}

// Turning a connection off pauses it: an issue reported meanwhile waits for
// it, and turning it back on files the issue.
func TestDisabledConnectionPausesDB(t *testing.T) {
	tf := newTrackerFixture(t)
	ctx := t.Context()
	trackers := tf.worker.trackers
	off, on := false, true
	// Pausing needs nothing from the plugin, so it works while it is gone.
	tf.tracker.uninstalled = true
	if _, err := trackers.Update(ctx, tf.connID, ConnectionInput{Enabled: &off}, nil); err != nil {
		t.Fatal(err)
	}
	tf.tracker.uninstalled = false
	view, err := tf.svc.Create(ctx, tf.viewer(t, "a"), tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	if _, ts, _ := tf.state(t, view.Issue.ID); ts != TrackerPending || tf.tracker.creates != 0 {
		t.Fatalf("while off: state %s, creates %d; want pending with no call", ts, tf.tracker.creates)
	}
	if _, err := trackers.Update(ctx, tf.connID, ConnectionInput{Enabled: &on}, nil); err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	if _, ts, ext := tf.state(t, view.Issue.ID); ts != TrackerSent || ext == "" {
		t.Fatalf("after turning it back on: state %s, external %q; want filed", ts, ext)
	}
}

// Secret settings are stored encrypted and never returned. An edit that
// leaves one blank keeps it, the plugin still gets it, text the plugin wrote
// has it masked, and a new address needs it entered again.
func TestTrackerSecretSettingsDB(t *testing.T) {
	tf := newTrackerFixture(t)
	ctx := t.Context()
	trackers := tf.worker.trackers
	const token = "s3cret-board-token"
	conn, err := trackers.Update(ctx, tf.connID, ConnectionInput{Config: map[string]any{"board": "a", "token": token}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(conn.Config, map[string]any{"board": "a"}) || !reflect.DeepEqual(conn.SecretConfigSet, []string{"token"}) {
		t.Fatalf("returned config %v, secrets set %v; want only the board, and the token named", conn.Config, conn.SecretConfigSet)
	}
	var stored string
	if err := tf.pool.QueryRow(ctx, `SELECT config_ciphertext FROM issue_tracker_connections WHERE id = $1`, tf.connID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored == "" || strings.Contains(stored, token) || strings.Contains(stored, `"board"`) {
		t.Fatalf("stored settings %q, want them encrypted", stored)
	}
	tf.tracker.token = ""
	if _, err := trackers.Update(ctx, tf.connID, ConnectionInput{Config: map[string]any{"board": "a", "token": ""}}, nil); err != nil {
		t.Fatal(err)
	}
	if tf.tracker.token != token {
		t.Fatalf("plugin got token %q after a blank edit, want the stored one", tf.tracker.token)
	}
	if res, err := trackers.Test(ctx, tf.connID); err != nil || strings.Contains(res.Message, token) {
		t.Fatalf("test result %+v, %v; want the token masked", res, err)
	}
	// A new address, or any other setting changed, needs it entered again:
	// a setting can name where the plugin connects.
	address := "https://tracker.example"
	for name, in := range map[string]ConnectionInput{
		"new address":     {BaseURL: &address},
		"setting changed": {Config: map[string]any{"board": "b"}},
	} {
		_, err = trackers.Update(ctx, tf.connID, in, nil)
		var refused *ConnectionValidationError
		if !errors.As(err, &refused) || refused.FieldErrors["token"] == "" {
			t.Fatalf("%s without the token: %v, want a field error on token", name, err)
		}
	}
	// An issue id that quotes the token is never stored or shown.
	tf.tracker.idSuffix = "-" + token
	view, err := tf.svc.Create(ctx, tf.viewer(t, "a"), tf.report(CategoryVideo))
	if err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	var lastError string
	if err := tf.pool.QueryRow(ctx, `SELECT last_tracker_error FROM media_issues WHERE id = $1`, view.Issue.ID).Scan(&lastError); err != nil {
		t.Fatal(err)
	}
	if _, ts, ext := tf.state(t, view.Issue.ID); ts != TrackerPending || ext != "" || !strings.Contains(lastError, "credential") {
		t.Fatalf("after an id quoting the token: %s %q %q, want pending with no id and the error shown", ts, ext, lastError)
	}
	// Neither is a namespace that quotes it.
	tf.tracker.namespace = "board-" + token
	_, err = trackers.Update(ctx, tf.connID, ConnectionInput{Config: map[string]any{"board": "c", "token": token}}, nil)
	if refused, ok := errors.AsType[*ConnectionValidationError](err); !ok || !strings.Contains(refused.FormError, "credential") {
		t.Fatalf("namespace quoting the token: %v, want the save refused", err)
	}
	var namespace string
	if err := tf.pool.QueryRow(ctx, `SELECT tracker_namespace FROM issue_tracker_connections WHERE id = $1`, tf.connID).Scan(&namespace); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(namespace, token) {
		t.Fatalf("stored namespace %q quotes the token", namespace)
	}
}

// A tracker's secret settings go only to the address they were saved for:
// when the request server a connection borrows moves, they stop being sent
// until they are entered again.
func TestBorrowedServerMoveStopsSecretsDB(t *testing.T) {
	tf := newTrackerFixture(t)
	ctx := t.Context()
	server := "srv-" + tf.movieID
	if _, err := tf.pool.Exec(ctx, `INSERT INTO request_integrations (id, capability_id) VALUES ($1, 'requests')`, server); err != nil {
		t.Fatal(err)
	}
	servers := &fakeServers{servers: map[string]BorrowedServer{server: {BaseURL: "http://seerr-a", PluginID: "example.tracker", Enabled: true}}}
	trackers := NewTrackers(tf.svc.store, tf.worker.trackers.cipher, tf.tracker, servers)
	name := "Borrower " + tf.movieID
	const token = "tok-borrowed-123456"
	conn, err := trackers.Create(ctx, ConnectionInput{Name: &name, PluginID: "example.tracker", CapabilityID: "board",
		RequestIntegrationID: &server, Config: map[string]any{"board": "b", "token": token}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = tf.pool.Exec(context.Background(), `DELETE FROM issue_tracker_connections WHERE id = $1`, conn.ID)
		_, _ = tf.pool.Exec(context.Background(), `DELETE FROM request_integrations WHERE id = $1`, server)
	})
	if res, err := trackers.Test(ctx, conn.ID); err != nil || !res.OK {
		t.Fatalf("test before the move = %+v, %v; want ok", res, err)
	}
	servers.move(server, "http://seerr-b")
	if res, err := trackers.Test(ctx, conn.ID); err != nil || res.OK || !strings.Contains(res.Message, "address changed") {
		t.Fatalf("test after the move = %+v, %v; want refused for the moved address", res, err)
	}
	_, err = trackers.Update(ctx, conn.ID, ConnectionInput{Config: map[string]any{"board": "b"}}, nil)
	var refused *ConnectionValidationError
	if !errors.As(err, &refused) || refused.FieldErrors["token"] == "" {
		t.Fatalf("save without the token after the move: %v, want a field error on token", err)
	}
	if _, err := trackers.Update(ctx, conn.ID, ConnectionInput{Config: map[string]any{"board": "b", "token": token}}, nil); err != nil {
		t.Fatal(err)
	}
	if res, err := trackers.Test(ctx, conn.ID); err != nil || !res.OK {
		t.Fatalf("test after entering the token again = %+v, %v; want ok", res, err)
	}
}

// An issue reopened while the worker looks up a lost create is filed, not
// forgotten with the closed one.
func TestReopenDuringLookupIsFiledDB(t *testing.T) {
	tf := newTrackerFixture(t)
	ctx := t.Context()
	a := tf.viewer(t, "a")
	view, err := tf.svc.Create(ctx, a, tf.report(CategoryVideo))
	if err != nil {
		t.Fatal(err)
	}
	id := view.Issue.ID
	if _, err := tf.pool.Exec(ctx, `UPDATE media_issues SET tracker_create_attempted = true, tracker_attempts = 1,
		next_tracker_at = now() + interval '1 hour' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := tf.svc.AdminUpdate(ctx, Admin{UserID: a.UserID}, id, StatusResolved, nil, nil); err != nil {
		t.Fatal(err)
	}
	tf.tracker.onFind = func() {
		tf.tracker.onFind = nil
		if _, err := tf.svc.AdminUpdate(context.Background(), Admin{UserID: a.UserID}, id, StatusOpen, nil, nil); err != nil {
			t.Error(err)
		}
	}
	tf.pass(t)
	tf.pass(t)
	if status, ts, ext := tf.state(t, id); status != StatusOpen || ts != TrackerSent || ext == "" || tf.tracker.creates != 1 {
		t.Fatalf("after a reopen during the lookup: %s, state %s, external %q, creates %d; want open and filed",
			status, ts, ext, tf.tracker.creates)
	}
}

// A create whose answer was lost left a copy in the tracker; closing the
// issue in Silo finds that copy and closes it there too.
func TestLostCreateAnswerIsSettledOnCloseDB(t *testing.T) {
	tf := newTrackerFixture(t)
	ctx := t.Context()
	a := tf.viewer(t, "a")
	view, err := tf.svc.Create(ctx, a, tf.report(CategoryVideo))
	if err != nil {
		t.Fatal(err)
	}
	id := view.Issue.ID
	tf.tracker.mu.Lock()
	tf.tracker.issues["T-lost"], tf.tracker.bySilo[id] = "open", "T-lost"
	tf.tracker.mu.Unlock()
	// The create's answer was lost on its next-to-last attempt.
	if _, err := tf.pool.Exec(ctx, `UPDATE media_issues SET tracker_create_attempted = true, tracker_attempts = $2,
		next_tracker_at = now() + interval '1 hour' WHERE id = $1`, id, trackerMaxAttempts-1); err != nil {
		t.Fatal(err)
	}
	if _, err := tf.svc.AdminUpdate(ctx, Admin{UserID: a.UserID}, id, StatusResolved, nil, nil); err != nil {
		t.Fatal(err)
	}
	// The lookup fails on the last attempt: a copy may exist, so the closed
	// issue keeps looking instead of failing.
	tf.tracker.failFind = true
	tf.pass(t)
	var next *time.Time
	if err := tf.pool.QueryRow(ctx, `SELECT next_tracker_at FROM media_issues WHERE id = $1`, id).Scan(&next); err != nil {
		t.Fatal(err)
	}
	if _, ts, _ := tf.state(t, id); ts == TrackerFailed || next == nil {
		t.Fatalf("after the last lookup failed: state %s, next try %v; want it still looking", ts, next)
	}
	tf.tracker.failFind = false
	if _, err := tf.pool.Exec(ctx, `UPDATE media_issues SET next_tracker_at = now() WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	tf.pass(t)
	if _, ts, ext := tf.state(t, id); ts != TrackerSent || ext != "T-lost" || tf.tracker.issues["T-lost"] != "resolved" {
		t.Fatalf("after the close: state %s, external %q, tracker %s; want sent T-lost resolved", ts, ext, tf.tracker.issues["T-lost"])
	}
	if tf.tracker.creates != 0 {
		t.Fatalf("creates = %d, want 0", tf.tracker.creates)
	}
}

// A pull that read the tracker before a local change must not undo it.
func TestStalePullDoesNotUndoLocalChangeDB(t *testing.T) {
	tf := newTrackerFixture(t)
	ctx := t.Context()
	a := tf.viewer(t, "a")
	view, err := tf.svc.Create(ctx, a, tf.report(CategoryVideo))
	if err != nil {
		t.Fatal(err)
	}
	id := view.Issue.ID
	tf.pass(t)
	// Resolve locally, but run only a sync (no push yet): the tracker still
	// says open, which equals the status last seen, so nothing reverts.
	if _, err := tf.svc.AdminUpdate(ctx, Admin{UserID: a.UserID}, id, StatusResolved, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := tf.pool.Exec(ctx, `UPDATE media_issues SET next_tracker_at = now() + interval '1 hour', last_synced_at = NULL WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := tf.worker.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := tf.state(t, id); status != StatusResolved {
		t.Fatalf("after a stale pull: %s, want resolved", status)
	}
}

func TestMissingAndMovedTrackersDetachDB(t *testing.T) {
	tf := newTrackerFixture(t)
	ctx := t.Context()
	a := tf.viewer(t, "a")
	first, err := tf.svc.Create(ctx, a, tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	second, err := tf.svc.Create(ctx, a, tf.report(CategorySubtitles))
	if err != nil {
		t.Fatal(err)
	}
	tf.tracker.unsupportedCategory = CategoryMetadata
	refused, err := tf.svc.Create(ctx, a, tf.report(CategoryMetadata))
	if err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	if _, ts, _ := tf.state(t, refused.Issue.ID); ts != TrackerUnsupported {
		t.Fatalf("issue the tracker can't take: %s, want unsupported", ts)
	}
	_, _, ext := tf.state(t, first.Issue.ID)
	tf.tracker.mu.Lock()
	tf.tracker.gone[ext] = true
	tf.tracker.mu.Unlock()
	tf.pass(t)
	if _, ts, _ := tf.state(t, first.Issue.ID); ts != TrackerSent {
		t.Fatalf("after one confirmed miss: %s, want still sent", ts)
	}
	tf.pass(t)
	if _, ts, _ := tf.state(t, first.Issue.ID); ts != TrackerDetached {
		t.Fatalf("after two confirmed misses: %s, want detached", ts)
	}
	// The connection now points at another board: the other issue detaches
	// without a call, and the one the old board couldn't take, out of
	// retries, is tried on the new board.
	if _, err := tf.pool.Exec(ctx, `UPDATE media_issues SET next_tracker_at = NULL WHERE id = $1`, refused.Issue.ID); err != nil {
		t.Fatal(err)
	}
	tf.tracker.mu.Lock()
	tf.tracker.namespace, tf.tracker.unsupportedCategory = "board-b", ""
	tf.tracker.mu.Unlock()
	if _, err := tf.worker.trackers.Update(ctx, tf.connID, ConnectionInput{Config: map[string]any{"board": "b"}}, nil); err != nil {
		t.Fatal(err)
	}
	pushes := tf.tracker.pushes
	tf.pass(t)
	if _, ts, _ := tf.state(t, second.Issue.ID); ts != TrackerDetached || tf.tracker.pushes != pushes {
		t.Fatalf("after the namespace moved: %s, pushes %d -> %d; want detached with no call", ts, pushes, tf.tracker.pushes)
	}
	if _, ts, _ := tf.state(t, refused.Issue.ID); ts != TrackerSent {
		t.Fatalf("unsupported issue after the namespace moved: %s, want filed on the new board", ts)
	}
}

// A status push the host gave up on can land after a newer one: the tracker
// then shows the older status, which must not close the reopened issue.
func TestLatePushLandingKeepsSiloStatusDB(t *testing.T) {
	tf := newTrackerFixture(t)
	ctx := t.Context()
	a := tf.viewer(t, "a")
	view, err := tf.svc.Create(ctx, a, tf.report(CategoryVideo))
	if err != nil {
		t.Fatal(err)
	}
	id := view.Issue.ID
	tf.pass(t)
	_, _, ext := tf.state(t, id)
	admin := Admin{UserID: a.UserID}
	tf.tracker.failPush = true
	if _, err := tf.svc.AdminUpdate(ctx, admin, id, StatusResolved, nil, nil); err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	tf.tracker.failPush = false
	if _, err := tf.svc.AdminUpdate(ctx, admin, id, StatusOpen, nil, nil); err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	tf.tracker.set(ext, StatusResolved) // the abandoned push lands
	tf.pass(t)
	tf.pass(t)
	tf.tracker.mu.Lock()
	remote := tf.tracker.issues[ext]
	tf.tracker.mu.Unlock()
	if status, _, _ := tf.state(t, id); status != StatusOpen || remote != StatusOpen {
		t.Fatalf("after the late landing: Silo %s, tracker %s; want both open", status, remote)
	}
}

// relayFixture is a tracker fixture whose plugin relays messages, with the
// connection sharing comments and showing the tracker's messages.
func relayFixture(t *testing.T) *trackerFixture {
	t.Helper()
	tf := newTrackerFixture(t)
	tf.tracker.relays = true
	on := true
	if _, err := tf.worker.trackers.Update(t.Context(), tf.connID, ConnectionInput{RelayComments: &on, ShowTrackerMessages: &on}, nil); err != nil {
		t.Fatal(err)
	}
	return tf
}

// Turning sharing off while one comment is being sent keeps the ones queued
// after it in Silo: each is read, with the switch, just before it is sent.
func TestSharingStoppedDuringSendKeepsTheRestDB(t *testing.T) {
	tf := relayFixture(t)
	ctx := t.Context()
	a := tf.viewer(t, "a")
	view, err := tf.svc.Create(ctx, a, tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	for _, body := range []string{"First", "Second"} {
		if _, err := tf.svc.Comment(ctx, a, view.Report.ID, body, true); err != nil {
			t.Fatal(err)
		}
	}
	tf.tracker.onPost = func() {
		if _, err := tf.pool.Exec(ctx, `UPDATE issue_tracker_connections SET relay_comments = false`); err != nil {
			t.Error(err)
		}
	}
	tf.pass(t)
	if len(tf.tracker.posted) != 1 || tf.tracker.posted[0].GetBody() != "First" {
		t.Fatalf("posted %v, want only the comment in flight when sharing stopped", tf.tracker.posted)
	}
}

// Comments go to the tracker only when shared with the reporter's knowledge
// or addressed to every reporter, and the tracker's messages come back once
// each: written for reporters when it says so, for admins otherwise, and
// never as a copy of a comment Silo sent.
func TestCommentRelayBothWaysDB(t *testing.T) {
	tf := relayFixture(t)
	ctx := t.Context()
	a := tf.viewer(t, "a")
	view, err := tf.svc.Create(ctx, a, tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	_, _, ext := tf.state(t, view.Issue.ID)
	for _, c := range []struct {
		body  string
		shown bool
	}{{"Shared with me knowing", true}, {"Not told about sharing", false}} {
		if _, err := tf.svc.Comment(ctx, a, view.Report.ID, c.body, c.shown); err != nil {
			t.Fatal(err)
		}
	}
	admin := Admin{UserID: a.UserID}
	if _, err := tf.svc.AdminReply(ctx, admin, view.Issue.ID, "", "Looking into it"); err != nil {
		t.Fatal(err)
	}
	if _, err := tf.svc.AdminReply(ctx, admin, view.Issue.ID, view.Report.ID, "Only for you"); err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	var posted []string
	for _, m := range tf.tracker.posted {
		posted = append(posted, m.GetBody())
	}
	if want := []string{"Shared with me knowing", "Looking into it"}; !slices.Equal(posted, want) {
		t.Fatalf("posted %q, want %q", posted, want)
	}

	tf.tracker.reply(ext, "Replaced the file; please try again.", true)
	tf.tracker.reply(ext, "Grabbed release X from indexer Y.", false)
	for range 2 {
		if _, err := tf.pool.Exec(ctx, `UPDATE media_issues SET messages_synced_at = NULL WHERE id = $1`, view.Issue.ID); err != nil {
			t.Fatal(err)
		}
		tf.pass(t)
	}
	rows, err := tf.pool.Query(ctx, `SELECT body, audience, notify_state FROM media_issue_activity
		WHERE issue_id = $1 AND author_kind = 'tracker' AND kind = 'comment' ORDER BY created_at, id`, view.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	type entry struct{ body, audience, notify string }
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (entry, error) {
		var e entry
		return e, r.Scan(&e.body, &e.audience, &e.notify)
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []entry{{"Replaced the file; please try again.", AudienceReporters, "pending"}, {"Grabbed release X from indexer Y.", AudienceAdmins, "none"}}
	if !slices.Equal(got, want) {
		t.Fatalf("tracker entries %+v, want %+v", got, want)
	}
}

// A report withdrawn before its words reached the tracker takes its queued
// copy with it, so nothing a reporter took back leaves Silo later.
func TestWithdrawnReportTakesQueuedCopyDB(t *testing.T) {
	tf := relayFixture(t)
	ctx := t.Context()
	a, b := tf.viewer(t, "a"), tf.viewer(t, "b")
	view, err := tf.svc.Create(ctx, a, tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	tf.tracker.failPost = true
	joined := tf.report(CategoryAudio)
	joined.Description = "Same on my phone."
	vb, err := tf.svc.Create(ctx, b, joined)
	if err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	var queued int
	if err := tf.pool.QueryRow(ctx, `SELECT count(*) FROM media_issue_tracker_outbox WHERE issue_id = $1 AND state = 'pending'`,
		view.Issue.ID).Scan(&queued); err != nil || queued != 1 {
		t.Fatalf("queued %d, %v; want the joining report queued", queued, err)
	}
	if err := tf.svc.Withdraw(ctx, b, vb.Report.ID); err != nil {
		t.Fatal(err)
	}
	tf.tracker.failPost = false
	if _, err := tf.pool.Exec(ctx, `UPDATE media_issues SET next_message_at = now() WHERE id = $1`, view.Issue.ID); err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	if len(tf.tracker.posted) != 0 {
		t.Fatalf("posted %v after the report was withdrawn", tf.tracker.posted)
	}
}

// The tracker's echo of a comment Silo sent never comes back as the
// tracker's own message, even after the comment's report was withdrawn and
// its queue row went with it.
func TestWithdrawnCommentEchoStaysOutDB(t *testing.T) {
	tf := relayFixture(t)
	ctx := t.Context()
	a, b := tf.viewer(t, "a"), tf.viewer(t, "b")
	view, err := tf.svc.Create(ctx, a, tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	vb, err := tf.svc.Create(ctx, b, tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tf.svc.Comment(ctx, b, vb.Report.ID, "Taking this back later", true); err != nil {
		t.Fatal(err)
	}
	// Sent now, but not read back in the same pass.
	if _, err := tf.pool.Exec(ctx, `UPDATE media_issues SET messages_synced_at = now() WHERE id = $1`, view.Issue.ID); err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	if n := len(tf.tracker.posted); n == 0 || tf.tracker.posted[n-1].GetBody() != "Taking this back later" {
		t.Fatalf("posted %v, want the comment last", tf.tracker.posted)
	}
	if err := tf.svc.Withdraw(ctx, b, vb.Report.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tf.pool.Exec(ctx, `UPDATE media_issues SET messages_synced_at = NULL WHERE id = $1`, view.Issue.ID); err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	// The report's words and comment both came back as echoes; neither is
	// the tracker's.
	var back int
	if err := tf.pool.QueryRow(ctx, `SELECT count(*) FROM media_issue_activity WHERE issue_id = $1 AND author_kind = 'tracker'`,
		view.Issue.ID).Scan(&back); err != nil || back != 0 {
		t.Fatalf("%d echoes of the withdrawn report back on the timeline, %v", back, err)
	}
}

// A tracker message that still carries one of the connection's secrets after
// masking, written in an encoding the mask misses, is withheld from
// reporters and its text isn't kept.
func TestTrackerMessageCarryingSecretIsWithheldDB(t *testing.T) {
	tf := relayFixture(t)
	ctx := t.Context()
	if _, err := tf.worker.trackers.Update(ctx, tf.connID, ConnectionInput{Config: map[string]any{"board": "a", "token": "tok/abcdefghij"}}, nil); err != nil {
		t.Fatal(err)
	}
	a := tf.viewer(t, "a")
	view, err := tf.svc.Create(ctx, a, tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	_, _, ext := tf.state(t, view.Issue.ID)
	tf.tracker.reply(ext, "Use token tok%2fabcdefghij to check.", true)
	if _, err := tf.pool.Exec(ctx, `UPDATE media_issues SET messages_synced_at = NULL WHERE id = $1`, view.Issue.ID); err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	var body, audience string
	if err := tf.pool.QueryRow(ctx, `SELECT body, audience FROM media_issue_activity WHERE issue_id = $1 AND author_kind = 'tracker'`,
		view.Issue.ID).Scan(&body, &audience); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body, "abcdefghij") || audience != AudienceAdmins {
		t.Fatalf("stored %q for %s; want the text withheld, for administrators", body, audience)
	}
}

// A report joining an issue filed with a connection that is no longer the
// active one keeps its words in Silo: the reporter was told about the active
// tracker, not that one.
func TestJoiningReportRelaysOnlyToActiveTrackerDB(t *testing.T) {
	tf := relayFixture(t)
	ctx := t.Context()
	a, b := tf.viewer(t, "a"), tf.viewer(t, "b")
	view, err := tf.svc.Create(ctx, a, tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	name := "Another board " + tf.connID
	other, err := tf.worker.trackers.Create(ctx, ConnectionInput{Name: &name, PluginID: "example.tracker", CapabilityID: "board"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = tf.pool.Exec(context.Background(), `UPDATE issue_settings SET active_tracker_connection_id = NULL WHERE active_tracker_connection_id = $1`, other.ID)
		_, _ = tf.pool.Exec(context.Background(), `DELETE FROM issue_tracker_connections WHERE id = $1`, other.ID)
	})
	if _, err := tf.pool.Exec(ctx, `UPDATE issue_settings SET active_tracker_connection_id = $1`, other.ID); err != nil {
		t.Fatal(err)
	}
	joined := tf.report(CategoryAudio)
	joined.Description = "Same on my phone."
	if _, err := tf.svc.Create(ctx, b, joined); err != nil {
		t.Fatal(err)
	}
	var queued int
	if err := tf.pool.QueryRow(ctx, `SELECT count(*) FROM media_issue_tracker_outbox WHERE issue_id = $1`,
		view.Issue.ID).Scan(&queued); err != nil || queued != 0 {
		t.Fatalf("queued %d, %v; want the joining report kept in Silo", queued, err)
	}
}

// A connection turned off while one comment is being sent holds the ones
// queued after it: they wait, still queued, for it to come back.
func TestConnectionTurnedOffDuringSendHoldsTheRestDB(t *testing.T) {
	tf := relayFixture(t)
	ctx := t.Context()
	a := tf.viewer(t, "a")
	view, err := tf.svc.Create(ctx, a, tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	for _, body := range []string{"First", "Second"} {
		if _, err := tf.svc.Comment(ctx, a, view.Report.ID, body, true); err != nil {
			t.Fatal(err)
		}
	}
	tf.tracker.onPost = func() {
		if _, err := tf.pool.Exec(ctx, `UPDATE issue_tracker_connections SET enabled = false WHERE id = $1`, tf.connID); err != nil {
			t.Error(err)
		}
	}
	tf.pass(t)
	var pending int
	if err := tf.pool.QueryRow(ctx, `SELECT count(*) FROM media_issue_tracker_outbox WHERE issue_id = $1 AND state = 'pending'`,
		view.Issue.ID).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if len(tf.tracker.posted) != 1 || pending != 1 {
		t.Fatalf("posted %d, %d still queued; want only the comment in flight sent and the next one held", len(tf.tracker.posted), pending)
	}
}

// After a restore, a status change still wanted is sent even when the read
// that rebases its generation finds the tracker showing another status.
func TestRestoredPendingPushIsSentDB(t *testing.T) {
	tf := newTrackerFixture(t)
	tf.tracker.generations = true
	ctx := t.Context()
	a := tf.viewer(t, "a")
	view, err := tf.svc.Create(ctx, a, tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	_, _, ext := tf.state(t, view.Issue.ID)
	// The backup holds a reopen not yet sent, from when the tracker last
	// showed the issue open; since then the live server pushed more, and the
	// tracker shows it resolved at generation 8.
	if _, err := tf.pool.Exec(ctx, `UPDATE media_issues SET status = 'open', resolved_at = NULL, remote_status_seen = 'open',
		desired_status_gen = 3, pushed_status_gen = 2, tracker_generation_rebase = true, next_tracker_at = now() WHERE id = $1`,
		view.Issue.ID); err != nil {
		t.Fatal(err)
	}
	tf.tracker.set(ext, StatusResolved)
	tf.tracker.gens = map[string]int64{ext: 8}
	for range 2 {
		if _, err := tf.pool.Exec(ctx, `UPDATE media_issues SET next_tracker_at = now() WHERE id = $1 AND next_tracker_at IS NOT NULL`,
			view.Issue.ID); err != nil {
			t.Fatal(err)
		}
		tf.pass(t)
	}
	if status, _, _ := tf.state(t, view.Issue.ID); status != StatusOpen || tf.tracker.issues[ext] != StatusOpen || tf.tracker.gens[ext] <= 8 {
		t.Fatalf("Silo %s, tracker %s at generation %d; want the reopen sent above generation 8", status, tf.tracker.issues[ext], tf.tracker.gens[ext])
	}
}

// A generation-reporting tracker that keeps a finished issue as it is, and
// whose answer to Silo's close was lost, shows the kept status at that
// push's generation: Silo takes it as the push's outcome, not a reopen.
func TestKeptStatusAfterLostAnswerIsNoReopenDB(t *testing.T) {
	tf := newTrackerFixture(t)
	tf.tracker.generations = true
	ctx := t.Context()
	a := tf.viewer(t, "a")
	view, err := tf.svc.Create(ctx, a, tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	_, _, ext := tf.state(t, view.Issue.ID)
	tf.tracker.keep = map[string]bool{ext: true}
	tf.tracker.loseAnswer = true
	if _, err := tf.svc.AdminUpdate(ctx, Admin{UserID: a.UserID}, view.Issue.ID, StatusDismissed, nil, nil); err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	tf.tracker.loseAnswer = false
	tf.pass(t)
	tf.pass(t)
	if status, _, _ := tf.state(t, view.Issue.ID); status != StatusDismissed {
		t.Fatalf("status %s, want dismissed: the tracker kept the issue open at the push's generation, which isn't a reopen", status)
	}
}

// A tracker that reports generations and keeps a finished issue as it is
// records the generation it answered, so its own later changes are followed.
func TestKeptStatusWithGenerationsFollowsLaterChangesDB(t *testing.T) {
	tf := newTrackerFixture(t)
	tf.tracker.generations = true
	ctx := t.Context()
	a := tf.viewer(t, "a")
	view, err := tf.svc.Create(ctx, a, tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	_, _, ext := tf.state(t, view.Issue.ID)
	tf.tracker.keep = map[string]bool{ext: true}
	if _, err := tf.svc.AdminUpdate(ctx, Admin{UserID: a.UserID}, view.Issue.ID, StatusDismissed, nil, nil); err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	tf.pass(t)
	if status, _, _ := tf.state(t, view.Issue.ID); status != StatusDismissed {
		t.Fatalf("status %s, want dismissed: the kept status isn't a reopen", status)
	}
	tf.tracker.keep = nil
	tf.tracker.set(ext, StatusResolved)
	tf.pass(t)
	tf.tracker.set(ext, StatusOpen)
	tf.pass(t)
	if status, _, _ := tf.state(t, view.Issue.ID); status != StatusOpen {
		t.Fatalf("status %s, want open: the tracker reopened the issue after keeping it", status)
	}
}

// An issue whose last report is withdrawn while its first create is in
// flight goes when the tracker answers that it filed nothing, instead of
// being filed later with no report.
func TestWithdrawnDuringCreateWithNothingFiledGoesDB(t *testing.T) {
	tf := newTrackerFixture(t)
	ctx := t.Context()
	a := tf.viewer(t, "a")
	view, err := tf.svc.Create(ctx, a, tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	tf.tracker.createRetry, tf.tracker.nothingFiled = true, true
	tf.tracker.onCreate = func() {
		if err := tf.svc.Withdraw(ctx, a, view.Report.ID); err != nil {
			t.Error(err)
		}
	}
	tf.pass(t)
	var left int
	if err := tf.pool.QueryRow(ctx, `SELECT count(*) FROM media_issues WHERE id = $1`, view.Issue.ID).Scan(&left); err != nil || left != 0 {
		t.Fatalf("issue still there (%d, %v); want it gone with its last report", left, err)
	}
}

// A comment queued while the issue is being filed, by a transaction that
// still holds the issue's lock when filing records it, is scheduled to go.
func TestCommentQueuedWhileFilingIsScheduledDB(t *testing.T) {
	tf := relayFixture(t)
	ctx := t.Context()
	a := tf.viewer(t, "a")
	view, err := tf.svc.Create(ctx, a, tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	committed := make(chan error, 1)
	tf.tracker.onCreate = func() {
		tx, err := tf.pool.Begin(ctx)
		if err != nil {
			committed <- err
			return
		}
		uid := a.UserID
		act, err := tf.svc.store.insertActivity(ctx, tx, Activity{IssueID: view.Issue.ID, Kind: ActivityComment,
			Audience: AudienceReport, ReportID: view.Report.ID, AuthorKind: AuthorReporter, AuthorUserID: &uid,
			AuthorProfileID: a.ProfileID, Body: "Queued while filing"}, false)
		if err == nil {
			_, err = tf.svc.store.queueForTracker(ctx, tx, view.Issue.ID, act.ID, "", "", 0)
		}
		if err != nil {
			_ = tx.Rollback(ctx)
			committed <- err
			return
		}
		// Commit once the worker waits on the issue lock this transaction
		// holds, so filing's write sees the comment only after its own
		// statement started.
		var pid int
		if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			_ = tx.Rollback(ctx)
			committed <- err
			return
		}
		go func() {
			for range 200 {
				// The filing worker's lock on the issue (lockClaimed), blocked
				// by this transaction, not another session's wait.
				var blocked bool
				if err := tf.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
					WHERE $1 = ANY(pg_blocking_pids(pid)) AND query LIKE '%tracker_lease_token = $2%FOR UPDATE OF i%')`,
					pid).Scan(&blocked); err != nil {
					_ = tx.Rollback(ctx)
					committed <- err
					return
				}
				if blocked {
					committed <- tx.Commit(ctx)
					return
				}
				time.Sleep(25 * time.Millisecond) //nolint:forbidigo // poll interval while waiting on observable state: the worker blocked on the issue lock
			}
			_ = tx.Rollback(ctx)
			committed <- errors.New("filing never waited on the issue lock")
		}()
	}
	tf.pass(t)
	if err := <-committed; err != nil {
		t.Fatal(err)
	}
	var due bool
	if err := tf.pool.QueryRow(ctx, `SELECT next_message_at IS NOT NULL FROM media_issues WHERE id = $1`, view.Issue.ID).Scan(&due); err != nil || !due {
		t.Fatalf("comment queued during filing scheduled: %v, %v; want it due", due, err)
	}
}

// An issue in a category the tracker doesn't take stays in Silo, and a reopen
// doesn't file it either.
func TestExcludedCategoryStaysInSiloDB(t *testing.T) {
	tf := newTrackerFixture(t)
	tf.tracker.categories = []string{CategoryAudio}
	// As after a plugin update: the copy intake and reporters' notice read
	// is refreshed.
	if err := tf.worker.trackers.RefreshDeclared(t.Context()); err != nil {
		t.Fatal(err)
	}
	var copied []string
	if err := tf.pool.QueryRow(t.Context(), `SELECT tracker_categories FROM issue_tracker_connections WHERE id = $1`,
		tf.connID).Scan(&copied); err != nil || !slices.Equal(copied, []string{CategoryAudio}) {
		t.Fatalf("declared categories %v, %v; want the plugin's", copied, err)
	}
	ctx := t.Context()
	a := tf.viewer(t, "a")
	view, err := tf.svc.Create(ctx, a, tf.report(CategoryMetadata))
	if err != nil {
		t.Fatal(err)
	}
	for _, to := range []string{StatusDismissed, StatusOpen} {
		if _, err := tf.svc.AdminUpdate(ctx, Admin{UserID: a.UserID}, view.Issue.ID, to, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	tf.pass(t)
	if _, ts, _ := tf.state(t, view.Issue.ID); ts != TrackerNone || tf.tracker.creates != 0 {
		t.Fatalf("tracker state %s, creates %d; want it kept in Silo", ts, tf.tracker.creates)
	}
}

// A tracker that reports status generations settles a push whose answer was
// lost by the generation alone: once it holds the pushed generation, the push
// landed and isn't sent again, and a change the tracker makes after that is
// its own, which Silo follows instead of pushing its old status over it.
func TestGenerationSettlesLostPushDB(t *testing.T) {
	tf := newTrackerFixture(t)
	tf.tracker.generations = true
	ctx := t.Context()
	a := tf.viewer(t, "a")
	view, err := tf.svc.Create(ctx, a, tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	_, _, ext := tf.state(t, view.Issue.ID)
	tf.tracker.loseAnswer = true
	if _, err := tf.svc.AdminUpdate(ctx, Admin{UserID: a.UserID}, view.Issue.ID, StatusDismissed, nil, nil); err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	tf.tracker.loseAnswer = false
	pushes := tf.tracker.pushes
	// Any retry left due runs now; the read settles the lost push.
	if _, err := tf.pool.Exec(ctx, `UPDATE media_issues SET next_tracker_at = now() WHERE id = $1 AND next_tracker_at IS NOT NULL`,
		view.Issue.ID); err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	if status, _, _ := tf.state(t, view.Issue.ID); status != StatusDismissed || tf.tracker.pushes != pushes {
		t.Fatalf("status %s, pushes %d -> %d; want the lost push settled without sending it again", status, pushes, tf.tracker.pushes)
	}
	// The tracker's automated worker reopens it afterwards.
	tf.tracker.set(ext, StatusOpen)
	tf.pass(t)
	if status, _, _ := tf.state(t, view.Issue.ID); status != StatusOpen {
		t.Fatalf("status %s, want open: the tracker reopened it after the lost push landed", status)
	}
	if tf.tracker.pushes != pushes || tf.tracker.issues[ext] != StatusOpen {
		t.Fatalf("pushes %d -> %d, tracker %s; want no push over the tracker's reopen", pushes, tf.tracker.pushes, tf.tracker.issues[ext])
	}
}

// An automated tracker keeps a failed repair as it is: closing the issue in
// Silo changes nothing there, and the plugin says which status the tracker
// kept. Silo's close stands, instead of the tracker's unchanged "open"
// reopening it. The tracker reports no status generations.
func TestTrackerKeepingFinishedIssueDoesNotReopenDB(t *testing.T) {
	tf := newTrackerFixture(t)
	ctx := t.Context()
	a := tf.viewer(t, "a")
	view, err := tf.svc.Create(ctx, a, tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	_, _, ext := tf.state(t, view.Issue.ID)
	tf.tracker.keep = map[string]bool{ext: true}
	if _, err := tf.svc.AdminUpdate(ctx, Admin{UserID: a.UserID}, view.Issue.ID, StatusDismissed, nil, nil); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		tf.pass(t)
	}
	if status, _, _ := tf.state(t, view.Issue.ID); status != StatusDismissed {
		t.Fatalf("status %s, want dismissed: the tracker kept its status, which isn't a reopen", status)
	}
	// A change the tracker does take is still followed.
	tf.tracker.keep = nil
	if _, err := tf.svc.AdminUpdate(ctx, Admin{UserID: a.UserID}, view.Issue.ID, StatusOpen, nil, nil); err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	tf.tracker.set(ext, StatusResolved)
	tf.pass(t)
	if status, _, _ := tf.state(t, view.Issue.ID); status != StatusResolved {
		t.Fatalf("status %s, want resolved from the tracker", status)
	}
}

// A create resent without a definite answer to the last one is marked
// unconfirmed, so a tracker that isn't idempotent doesn't file twice. A later
// attempt that filed nothing doesn't settle the earlier one; a "held" answer
// fails the issue at once, and an administrator's Retry clears the mark.
func TestUnconfirmedCreateIsMarkedDB(t *testing.T) {
	tf := newTrackerFixture(t)
	ctx := t.Context()
	view, err := tf.svc.Create(ctx, tf.viewer(t, "a"), tf.report(CategoryVideo))
	if err != nil {
		t.Fatal(err)
	}
	id := view.Issue.ID
	again := func() {
		t.Helper()
		if _, err := tf.pool.Exec(ctx, `UPDATE media_issues SET next_tracker_at = now() WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
		tf.pass(t)
	}
	tf.tracker.createRetry = true
	tf.pass(t) // first send; its answer says nothing about what was filed
	tf.tracker.nothingFiled = true
	again() // unconfirmed; this attempt filed nothing, but the first may have
	again() // still unconfirmed
	tf.tracker.createHeld = true
	again() // held: fails at once
	var next *time.Time
	if err := tf.pool.QueryRow(ctx, `SELECT next_tracker_at FROM media_issues WHERE id = $1`, id).Scan(&next); err != nil {
		t.Fatal(err)
	}
	if _, ts, _ := tf.state(t, id); ts != TrackerFailed || next != nil {
		t.Fatalf("after held: state %s, next try %v; want failed with no retry", ts, next)
	}
	if err := tf.svc.AdminForward(ctx, id); err != nil {
		t.Fatal(err)
	}
	tf.tracker.createHeld = false
	tf.pass(t) // after the administrator's Retry; this attempt filed nothing
	tf.tracker.createRetry = false
	again()
	want := []bool{false, true, true, true, false, false}
	if fmt.Sprint(tf.tracker.unconfirmed) != fmt.Sprint(want) {
		t.Fatalf("filing_unconfirmed per create = %v, want %v", tf.tracker.unconfirmed, want)
	}
	if _, ts, ext := tf.state(t, id); ts != TrackerSent || ext == "" {
		t.Fatalf("after Retry: state %s, external %q; want sent", ts, ext)
	}
}

// The version names the library folder that holds the file, matched at a
// path boundary, and filing fills it in for an issue reported before the
// folder was known.
func TestCreateCarriesLibraryRootDB(t *testing.T) {
	tf := newTrackerFixture(t)
	ctx := t.Context()
	view, err := tf.svc.Create(ctx, tf.viewer(t, "a"), tf.report(CategoryVideo))
	if err != nil {
		t.Fatal(err)
	}
	var folderID int
	var path string
	if err := tf.pool.QueryRow(ctx, `SELECT media_folder_id, file_path FROM media_files WHERE id = $1`, tf.fileIDs[0]).
		Scan(&folderID, &path); err != nil {
		t.Fatal(err)
	}
	root := path[:strings.LastIndex(path, "/")]
	// A longer path that only shares characters with the file's path, not a
	// folder above it: it must not win.
	decoy := strings.TrimSuffix(path, ".mkv")
	for _, p := range []string{root, decoy} {
		if _, err := tf.pool.Exec(ctx, `INSERT INTO media_folder_paths (media_folder_id, path) VALUES ($1, $2)`, folderID, p); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = tf.pool.Exec(context.Background(), `DELETE FROM media_folder_paths WHERE path = ANY($1)`, []string{root, decoy})
	})
	tf.pass(t)
	if _, ts, _ := tf.state(t, view.Issue.ID); ts != TrackerSent || len(tf.tracker.versions) == 0 {
		t.Fatalf("state %s after %d creates; want sent", ts, len(tf.tracker.versions))
	}
	if got := tf.tracker.versions[0].GetLibraryRoot(); got != root {
		t.Fatalf("library_root = %q, want %q", got, root)
	}
}

// The tracker's note reaches the administrator timeline once per change,
// never the reporters.
func TestTrackerNoteRecordedOnceDB(t *testing.T) {
	tf := newTrackerFixture(t)
	ctx := t.Context()
	view, err := tf.svc.Create(ctx, tf.viewer(t, "a"), tf.report(CategoryVideo))
	if err != nil {
		t.Fatal(err)
	}
	id := view.Issue.ID
	tf.pass(t)
	_, _, ext := tf.state(t, id)
	notes := func() []string {
		t.Helper()
		rows, err := tf.pool.Query(ctx, `SELECT audience || ' ' || body FROM media_issue_activity
			WHERE issue_id = $1 AND author_kind = 'tracker' ORDER BY created_at, id`, id)
		if err != nil {
			t.Fatal(err)
		}
		out, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	tf.tracker.mu.Lock()
	tf.tracker.notes = map[string]string{ext: "Marked resolved: re-searched the release."}
	tf.tracker.mu.Unlock()
	tf.pass(t)
	tf.pass(t)
	tf.tracker.mu.Lock()
	tf.tracker.notes[ext] = "Marked rejected: the file plays correctly."
	tf.tracker.mu.Unlock()
	tf.pass(t)
	want := []string{"admins Marked resolved: re-searched the release.", "admins Marked rejected: the file plays correctly."}
	if got := notes(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("tracker notes = %q, want %q", got, want)
	}
}

// Words that went to the tracker count against the account's daily writes
// for good: withdrawing the report that carried them frees nothing, so a loop
// of joining with words and withdrawing can't send the tracker text without
// end. A shared comment counts once.
func TestTrackerSharesOutliveWithdrawalDB(t *testing.T) {
	tf := relayFixture(t)
	ctx := t.Context()
	a, b := tf.viewer(t, "a"), tf.viewer(t, "b")
	view, err := tf.svc.Create(ctx, a, tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	shared := func(v Viewer, n int) {
		if _, err := tf.pool.Exec(ctx, `INSERT INTO media_issue_tracker_shares (user_id) SELECT $1 FROM generate_series(1, $2::integer)`,
			v.UserID, n); err != nil {
			t.Fatal(err)
		}
	}
	// a's issue, earlier shares and this comment reach the limit exactly.
	shared(a, MaxDailyReporterWrites-2)
	if _, err := tf.svc.Comment(ctx, a, view.Report.ID, "Still broken.", true); err != nil {
		t.Fatalf("a shared comment at the limit = %v; want it counted once", err)
	}
	shared(b, MaxDailyReporterWrites-1)
	joined := tf.report(CategoryAudio)
	joined.Description = "Same on my phone."
	first, err := tf.svc.Create(ctx, b, joined)
	if err != nil {
		t.Fatal(err)
	}
	if err := tf.svc.Withdraw(ctx, b, first.Report.ID); err != nil {
		t.Fatal(err)
	}
	again := tf.report(CategoryAudio)
	again.Description = joined.Description
	if _, err := tf.svc.Create(ctx, b, again); !errors.Is(err, ErrDailyLimit) {
		t.Fatalf("joining with words again after withdrawing = %v, want ErrDailyLimit", err)
	}
}

// The messages recorded as read for one issue are bounded: the page that
// reaches the limit, even exactly, tells administrators and leaves the
// cursor, and Silo records no more.
func TestInboundLedgerIsBoundedDB(t *testing.T) {
	tf := relayFixture(t)
	ctx := t.Context()
	view, err := tf.svc.Create(ctx, tf.viewer(t, "a"), tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	_, _, ext := tf.state(t, view.Issue.ID)
	var before string
	if err := tf.pool.QueryRow(ctx, `SELECT message_cursor FROM media_issues WHERE id = $1`, view.Issue.ID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if _, err := tf.pool.Exec(ctx, `INSERT INTO media_issue_tracker_inbound (issue_id, external_message_id)
		SELECT $1, 'earlier-' || n FROM generate_series(1, $2::integer) n`, view.Issue.ID, maxInboundRecords-3); err != nil {
		t.Fatal(err)
	}
	// Read messages without the status read a pass forces, which would
	// clear the note.
	read := func(bodies ...string) (recorded int, cursor, note string) {
		t.Helper()
		for _, body := range bodies {
			tf.tracker.reply(ext, body, true)
		}
		if _, err := tf.pool.Exec(ctx, `UPDATE media_issues SET messages_synced_at = NULL WHERE id = $1`, view.Issue.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := tf.worker.Run(ctx); err != nil {
			t.Fatal(err)
		}
		if err := tf.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM media_issue_tracker_inbound WHERE issue_id = $1),
			message_cursor, last_tracker_error FROM media_issues WHERE id = $1`, view.Issue.ID).Scan(&recorded, &cursor, &note); err != nil {
			t.Fatal(err)
		}
		return recorded, cursor, note
	}
	// This page fills the record exactly.
	if recorded, cursor, note := read("One", "Two", "Three"); recorded != maxInboundRecords || cursor != before || !strings.Contains(note, "stopped reading") {
		t.Fatalf("recorded %d, cursor %q (was %q), note %q; want %d, the cursor left, administrators told",
			recorded, cursor, before, note, maxInboundRecords)
	}
	if recorded, _, _ := read("Four"); recorded != maxInboundRecords {
		t.Fatalf("recorded %d after the limit, want %d", recorded, maxInboundRecords)
	}
}

// An issue whose last report is withdrawn while a create is out goes once
// the tracker confirms it holds no copy, instead of being filed with no
// report.
func TestWithdrawnDuringUnansweredCreateGoesDB(t *testing.T) {
	tf := newTrackerFixture(t)
	ctx := t.Context()
	a := tf.viewer(t, "a")
	view, err := tf.svc.Create(ctx, a, tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	tf.tracker.createRetry = true
	tf.tracker.onCreate = func() {
		if err := tf.svc.Withdraw(ctx, a, view.Report.ID); err != nil {
			t.Error(err)
		}
	}
	tf.pass(t)
	tf.tracker.createRetry = false
	if _, err := tf.pool.Exec(ctx, `UPDATE media_issues SET next_tracker_at = now() WHERE id = $1`, view.Issue.ID); err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	var left int
	if err := tf.pool.QueryRow(ctx, `SELECT count(*) FROM media_issues WHERE id = $1`, view.Issue.ID).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 || len(tf.tracker.unconfirmed) != 1 {
		t.Fatalf("issue left %d, creates sent %d; want it gone after the one create", left, len(tf.tracker.unconfirmed))
	}
}

// A comment written while an administrator saves the connection isn't
// queued under the sharing setting that save may be turning off.
func TestCommentDuringConnectionSaveStaysInSiloDB(t *testing.T) {
	tf := relayFixture(t)
	ctx := t.Context()
	a := tf.viewer(t, "a")
	view, err := tf.svc.Create(ctx, a, tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	save, err := tf.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = save.Rollback(ctx) }()
	if _, err := save.Exec(ctx, `SELECT revision FROM issue_tracker_connections WHERE id = $1 FOR UPDATE`, tf.connID); err != nil {
		t.Fatal(err)
	}
	// The save stays open: the comment neither waits for it nor queues.
	commentCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := tf.svc.Comment(commentCtx, a, view.Report.ID, "Written during the save.", true); err != nil {
		t.Fatalf("comment during the save = %v; want it kept in Silo without waiting", err)
	}
	var queued int
	if err := tf.pool.QueryRow(ctx, `SELECT count(*) FROM media_issue_tracker_outbox WHERE issue_id = $1`,
		view.Issue.ID).Scan(&queued); err != nil || queued != 0 {
		t.Fatalf("queued %d, %v; want the comment kept in Silo", queued, err)
	}
}

// After the connection's settings change, the tracker's messages read until
// the backlog is read through are for administrators: they may quote a
// credential the mask no longer knows. Later ones reach reporters again.
func TestMessagesAfterSettingsChangeAreForAdminsDB(t *testing.T) {
	tf := relayFixture(t)
	ctx := t.Context()
	view, err := tf.svc.Create(ctx, tf.viewer(t, "a"), tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	_, _, ext := tf.state(t, view.Issue.ID)
	if _, err := tf.worker.trackers.Update(ctx, tf.connID, ConnectionInput{Config: map[string]any{"board": "a", "token": "rotated-token"}}, nil); err != nil {
		t.Fatal(err)
	}
	read := func(body string) string {
		t.Helper()
		tf.tracker.reply(ext, body, true)
		if _, err := tf.pool.Exec(ctx, `UPDATE media_issues SET messages_synced_at = NULL WHERE id = $1`, view.Issue.ID); err != nil {
			t.Fatal(err)
		}
		tf.pass(t)
		var audience string
		if err := tf.pool.QueryRow(ctx, `SELECT audience FROM media_issue_activity WHERE issue_id = $1 AND author_kind = 'tracker' AND body = $2`,
			view.Issue.ID, body).Scan(&audience); err != nil {
			t.Fatal(err)
		}
		return audience
	}
	if got := read("The old key was old-token."); got != AudienceAdmins {
		t.Fatalf("message read after the change is for %s, want administrators", got)
	}
	if got := read("Fixed now."); got != AudienceReporters {
		t.Fatalf("message after the backlog was read through is for %s, want reporters", got)
	}
}

// readReply has the tracker post body on the issue and reads it back at the
// next pass, answering who it is for and whether reporters are notified.
func (tf *trackerFixture) readReply(t *testing.T, issueID, body string) (audience, notify string) {
	t.Helper()
	ctx := t.Context()
	_, _, ext := tf.state(t, issueID)
	tf.tracker.reply(ext, body, true)
	if _, err := tf.pool.Exec(ctx, `UPDATE media_issues SET messages_synced_at = NULL WHERE id = $1`, issueID); err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	if err := tf.pool.QueryRow(ctx, `SELECT audience, notify_state FROM media_issue_activity
		WHERE issue_id = $1 AND author_kind = 'tracker' AND body = $2`, issueID, body).Scan(&audience, &notify); err != nil {
		t.Fatal(err)
	}
	return audience, notify
}

// A connection borrowing a request server's key holds the tracker's next
// messages for administrators once that server's key changes, as for a key
// of its own.
func TestBorrowedKeyChangeHoldsMessagesDB(t *testing.T) {
	tf := relayFixture(t)
	ctx := t.Context()
	server := "srv-" + tf.movieID
	if _, err := tf.pool.Exec(ctx, `INSERT INTO request_integrations (id, capability_id) VALUES ($1, 'requests')`, server); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = tf.pool.Exec(context.Background(), `UPDATE issue_tracker_connections SET request_integration_id = NULL WHERE id = $1`, tf.connID)
		_, _ = tf.pool.Exec(context.Background(), `DELETE FROM request_integrations WHERE id = $1`, server)
	})
	servers := &fakeServers{servers: map[string]BorrowedServer{server: {BaseURL: "http://seerr-a", APIKey: "old-key",
		PluginID: "example.tracker", Enabled: true, Revision: 1}}}
	tf.worker.trackers.borrowed = servers
	if _, err := tf.worker.trackers.Update(ctx, tf.connID, ConnectionInput{RequestIntegrationID: &server}, nil); err != nil {
		t.Fatal(err)
	}
	view, err := tf.svc.Create(ctx, tf.viewer(t, "a"), tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	if got, _ := tf.readReply(t, view.Issue.ID, "Looking into it."); got != AudienceReporters {
		t.Fatalf("reply before the key changed is for %s, want reporters", got)
	}
	servers.rotate(server, "new-key")
	if got, _ := tf.readReply(t, view.Issue.ID, "The old key was old-key."); got != AudienceAdmins {
		t.Fatalf("reply read after the borrowed key changed is for %s, want administrators", got)
	}
}

// A create first attempted before the connection's settings changed, and
// recorded after, keeps the older mark: the tracker's copy may already hold
// messages quoting the old credentials.
func TestCreateRecordedAfterChangeHoldsMessagesDB(t *testing.T) {
	tf := relayFixture(t)
	ctx := t.Context()
	view, err := tf.svc.Create(ctx, tf.viewer(t, "a"), tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	tf.tracker.createRetry = true
	tf.pass(t)
	tf.tracker.createRetry = false
	// The unanswered create landed, and the tracker wrote on its copy.
	tf.tracker.mu.Lock()
	tf.tracker.issues["T-landed"], tf.tracker.bySilo[view.Issue.ID] = "open", "T-landed"
	tf.tracker.mu.Unlock()
	tf.tracker.reply("T-landed", "Filed with the old token.", true)
	if _, err := tf.worker.trackers.Update(ctx, tf.connID, ConnectionInput{Config: map[string]any{"board": "a", "token": "rotated-token"}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := tf.pool.Exec(ctx, `UPDATE media_issues SET next_tracker_at = now() WHERE id = $1`, view.Issue.ID); err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	if _, state, _ := tf.state(t, view.Issue.ID); state != TrackerSent {
		t.Fatalf("tracker state %s, want sent", state)
	}
	if _, err := tf.pool.Exec(ctx, `UPDATE media_issues SET messages_synced_at = NULL WHERE id = $1`, view.Issue.ID); err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	var audience string
	if err := tf.pool.QueryRow(ctx, `SELECT audience FROM media_issue_activity WHERE issue_id = $1 AND author_kind = 'tracker'`,
		view.Issue.ID).Scan(&audience); err != nil {
		t.Fatal(err)
	}
	if audience != AudienceAdmins {
		t.Fatalf("message on a copy from a create attempted before the change is for %s, want administrators", audience)
	}
}

// An issue left with no report and no create out is never filed: it goes,
// as when its last report was withdrawn.
func TestReportlessIssueIsNeverFiledDB(t *testing.T) {
	tf := newTrackerFixture(t)
	ctx := t.Context()
	a := tf.viewer(t, "a")
	view, err := tf.svc.Create(ctx, a, tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	// A cleared attempt whose orphan delete then failed: the report went
	// while the attempt kept the issue.
	for _, stmt := range []string{
		`UPDATE media_issues SET tracker_create_attempted = true, filing_ref = 'ref-1' WHERE id = $1`,
		`DELETE FROM media_issue_reports WHERE issue_id = $1`,
		`UPDATE media_issues SET tracker_create_attempted = false, filing_ref = '', filing_source_report_id = NULL WHERE id = $1`,
	} {
		if _, err := tf.pool.Exec(ctx, stmt, view.Issue.ID); err != nil {
			t.Fatal(err)
		}
	}
	tf.pass(t)
	var left int
	if err := tf.pool.QueryRow(ctx, `SELECT count(*) FROM media_issues WHERE id = $1`, view.Issue.ID).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 || len(tf.tracker.unconfirmed) != 0 {
		t.Fatalf("issue left %d, creates sent %d; want it gone with nothing filed", left, len(tf.tracker.unconfirmed))
	}
}

// However many messages a tracker sends at once, reporters are notified of
// the issue once a pass: each notice goes to every reporter on it.
func TestTrackerMessagesNotifyOncePerPassDB(t *testing.T) {
	tf := relayFixture(t)
	ctx := t.Context()
	view, err := tf.svc.Create(ctx, tf.viewer(t, "a"), tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	_, _, ext := tf.state(t, view.Issue.ID)
	for _, body := range []string{"One", "Two", "Three"} {
		tf.tracker.reply(ext, body, true)
	}
	if _, err := tf.pool.Exec(ctx, `UPDATE media_issues SET messages_synced_at = NULL WHERE id = $1`, view.Issue.ID); err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	var shown, notified int
	if err := tf.pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE notify_state <> 'none') FROM media_issue_activity
		WHERE issue_id = $1 AND author_kind = 'tracker' AND audience = 'reporters'`, view.Issue.ID).Scan(&shown, &notified); err != nil {
		t.Fatal(err)
	}
	if shown != 3 || notified != 1 {
		t.Fatalf("%d messages for reporters, %d notified; want 3 and 1", shown, notified)
	}
}

// An administrator's Retry after a create that never got an answer sends it
// as unconfirmed again: only a tracker that held the create asked them to
// check, so only then does Retry send it as confirmed.
func TestRetryAfterLostCreateStaysUnconfirmedDB(t *testing.T) {
	tf := newTrackerFixture(t)
	ctx := t.Context()
	view, err := tf.svc.Create(ctx, tf.viewer(t, "a"), tf.report(CategoryVideo))
	if err != nil {
		t.Fatal(err)
	}
	tf.tracker.createRetry = true
	tf.pass(t) // no answer to what was filed
	// Out of tries: failed for an administrator's Retry.
	if _, err := tf.pool.Exec(ctx, `UPDATE media_issues SET tracker_state = 'failed', next_tracker_at = NULL WHERE id = $1`,
		view.Issue.ID); err != nil {
		t.Fatal(err)
	}
	if err := tf.svc.AdminForward(ctx, view.Issue.ID); err != nil {
		t.Fatal(err)
	}
	tf.tracker.createRetry = false
	tf.pass(t)
	if want := []bool{false, true}; fmt.Sprint(tf.tracker.unconfirmed) != fmt.Sprint(want) {
		t.Fatalf("filing_unconfirmed per create = %v, want %v", tf.tracker.unconfirmed, want)
	}
}

// A restore from before an issue's first filing attempt sends the tracker the
// ref the live server sent, so a tracker idempotent on the ref answers with
// the copy it filed instead of filing a second one.
func TestRestoredFilingReusesItsRefDB(t *testing.T) {
	tf := newTrackerFixture(t)
	ctx := t.Context()
	tf.tracker.refKeyed = true
	view, err := tf.svc.Create(ctx, tf.viewer(t, "a"), tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	_, _, filed := tf.state(t, view.Issue.ID)
	// The restored copy predates the first attempt.
	if _, err := tf.pool.Exec(ctx, `UPDATE media_issues SET tracker_state = 'pending', external_id = '', external_url = '',
		filing_ref = '', tracker_create_attempted = false, next_tracker_at = now() WHERE id = $1`, view.Issue.ID); err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	if _, state, ext := tf.state(t, view.Issue.ID); state != TrackerSent || ext != filed || tf.tracker.creates != 1 {
		t.Fatalf("after the restore: state %s, external %q (was %q), %d filed; want the first copy found, one filed",
			state, ext, filed, tf.tracker.creates)
	}
}

// A ref the tracker confirmed left no copy isn't sent again: the tracker may
// fence it, so the next attempt derives a new one.
func TestSettledFilingRefIsReplacedDB(t *testing.T) {
	tf := newTrackerFixture(t)
	ctx := t.Context()
	tf.tracker.unsupportedCategory = CategoryAudio
	view, err := tf.svc.Create(ctx, tf.viewer(t, "a"), tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	tf.tracker.unsupportedCategory = ""
	if _, err := tf.pool.Exec(ctx, `UPDATE media_issues SET next_tracker_at = now() WHERE id = $1`, view.Issue.ID); err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	if refs := tf.tracker.refs; len(refs) != 2 || refs[0] == "" || refs[0] == refs[1] {
		t.Fatalf("refs sent %q; want two different ones", refs)
	}
}

// When the report a create carried is withdrawn and the tracker confirms the
// create left no copy, the issue files again from the report left, in the
// same pass, under a new ref.
func TestWithdrawnSourceFilesAgainUnderNewRefDB(t *testing.T) {
	tf := newTrackerFixture(t)
	ctx := t.Context()
	a, b := tf.viewer(t, "a"), tf.viewer(t, "b")
	first, err := tf.svc.Create(ctx, a, tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	joined := tf.report(CategoryAudio)
	joined.Description = "Same on my phone."
	if _, err := tf.svc.Create(ctx, b, joined); err != nil {
		t.Fatal(err)
	}
	tf.tracker.createRetry = true
	tf.tracker.onCreate = func() {
		if err := tf.svc.Withdraw(ctx, a, first.Report.ID); err != nil {
			t.Error(err)
		}
	}
	tf.pass(t)
	tf.tracker.createRetry = false
	if _, err := tf.pool.Exec(ctx, `UPDATE media_issues SET next_tracker_at = now() WHERE id = $1`, first.Issue.ID); err != nil {
		t.Fatal(err)
	}
	tf.pass(t)
	if _, state, _ := tf.state(t, first.Issue.ID); state != TrackerSent {
		t.Fatalf("tracker state %s, want sent from the report left", state)
	}
	if refs := tf.tracker.refs; len(refs) != 2 || refs[0] == refs[1] {
		t.Fatalf("refs sent %q; want a new one after the settle", refs)
	}
}

// The credentials mark a first filing stores names the borrowed key that
// create was sent with, however the request server changes around the read.
func TestFilingMarkNamesTheKeySentDB(t *testing.T) {
	tf := relayFixture(t)
	ctx := t.Context()
	server := "srv-" + tf.movieID
	if _, err := tf.pool.Exec(ctx, `INSERT INTO request_integrations (id, capability_id) VALUES ($1, 'requests')`, server); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = tf.pool.Exec(context.Background(), `UPDATE issue_tracker_connections SET request_integration_id = NULL WHERE id = $1`, tf.connID)
		_, _ = tf.pool.Exec(context.Background(), `DELETE FROM request_integrations WHERE id = $1`, server)
	})
	servers := &fakeServers{servers: map[string]BorrowedServer{server: {BaseURL: "http://seerr-a", APIKey: "key-1",
		PluginID: "example.tracker", Enabled: true, Revision: 1}}}
	tf.worker.trackers.borrowed = servers
	if _, err := tf.worker.trackers.Update(ctx, tf.connID, ConnectionInput{RequestIntegrationID: &server}, nil); err != nil {
		t.Fatal(err)
	}
	view, err := tf.svc.Create(ctx, tf.viewer(t, "a"), tf.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	servers.rotateOnRead = true
	tf.pass(t)
	var mark string
	if err := tf.pool.QueryRow(ctx, `SELECT messages_read_mark FROM media_issues WHERE id = $1`, view.Issue.ID).Scan(&mark); err != nil {
		t.Fatal(err)
	}
	if len(tf.tracker.keys) != 1 || !strings.HasSuffix(mark, "/"+strings.TrimPrefix(tf.tracker.keys[0], "key-")) {
		t.Fatalf("filing sent keys %q and stored mark %q; want the mark to name the key sent", tf.tracker.keys, mark)
	}
}
