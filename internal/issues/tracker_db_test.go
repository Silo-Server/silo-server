package issues

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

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
	// failPush makes SetIssueStatus time out without changing anything;
	// unsupportedCategory is a category CreateIssue can't take; idSuffix
	// ends every new external id.
	failPush            bool
	failFind            bool
	unsupportedCategory string
	idSuffix            string
}

func newFakeTracker() *fakeTracker {
	return &fakeTracker{namespace: "board-a", issues: map[string]string{}, bySilo: map[string]string{}, gone: map[string]bool{}}
}

func (f *fakeTracker) info() TrackerInfo {
	return TrackerInfo{PluginID: "example.tracker", CapabilityID: "board",
		Descriptor: &pluginv1.IssueTrackerDescriptor{ApiKeyOptional: true, BaseUrlOptional: true},
		Fields:     pluginsettings.Fields{Public: []string{"board"}, Secret: []string{"token"}}}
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

// fakeServers are request servers a connection can borrow from.
type fakeServers struct {
	mu      sync.Mutex
	servers map[string]BorrowedServer
}

func (f *fakeServers) RequestServer(_ context.Context, id string) (BorrowedServer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	server, ok := f.servers[id]
	if !ok {
		return BorrowedServer{}, ErrNotFound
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
	f.mu.Lock()
	defer f.mu.Unlock()
	if id, ok := f.bySilo[req.GetIssue().GetSiloIssueId()]; ok {
		return &pluginv1.CreateTrackerIssueResponse{Outcome: "found", ExternalId: id, Status: f.issues[id]}, nil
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
		out.States = append(out.States, &pluginv1.TrackerIssueState{ExternalId: id, Outcome: "found", Status: f.issues[id]})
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
	f.issues[req.GetExternalId()] = req.GetStatus()
	return &pluginv1.SetTrackerIssueStatusResponse{Outcome: "done"}, nil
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
	return &trackerFixture{fixture: f, tracker: tracker, worker: NewTrackerWorker(trackers, nil), connID: conn.ID}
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
	// So does the API key: a changed setting can point the plugin elsewhere.
	key := "tracker-api-key"
	if _, err := trackers.Update(ctx, tf.connID, ConnectionInput{APIKey: &key, Config: map[string]any{"token": token}}, nil); err != nil {
		t.Fatal(err)
	}
	_, err = trackers.Update(ctx, tf.connID, ConnectionInput{Config: map[string]any{"board": "b", "token": token}}, nil)
	if field, ok := errors.AsType[*FieldError](err); !ok || field.Field != "api_key" {
		t.Fatalf("setting changed without the API key: %v, want a field error on api_key", err)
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
	// A key of its own isn't asked for again while the connection borrows:
	// it isn't sent, and the editor doesn't show it.
	key := "own-api-key"
	if _, err := trackers.Update(ctx, conn.ID, ConnectionInput{APIKey: &key, Config: map[string]any{"token": token}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := trackers.Update(ctx, conn.ID, ConnectionInput{Config: map[string]any{"board": "c", "token": token}}, nil); err != nil {
		t.Fatalf("setting changed while borrowing, with a key of its own stored: %v, want saved", err)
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
