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
