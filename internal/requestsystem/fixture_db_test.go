package requestsystem_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/proto"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/requestsystem"
	"github.com/Silo-Server/silo-server/internal/secret"
)

const (
	waiting   = pluginv1.RequestPhase_REQUEST_PHASE_WAITING
	working   = pluginv1.RequestPhase_REQUEST_PHASE_WORKING
	done      = pluginv1.RequestPhase_REQUEST_PHASE_DONE
	attention = pluginv1.RequestPhase_REQUEST_PHASE_ATTENTION
	ended     = pluginv1.RequestPhase_REQUEST_PHASE_ENDED
	removed   = pluginv1.RequestPhase_REQUEST_PHASE_REMOVED

	notNeeded = pluginv1.RequestApproval_REQUEST_APPROVAL_NOT_NEEDED
	pending   = pluginv1.RequestApproval_REQUEST_APPROVAL_PENDING
	granted   = pluginv1.RequestApproval_REQUEST_APPROVAL_GRANTED
	declined  = pluginv1.RequestApproval_REQUEST_APPROVAL_DECLINED

	create  = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_CREATE
	approve = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_APPROVE
	decline = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_DECLINE
	cancel  = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_CANCEL
	retry   = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_RETRY

	stale      = pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_STALE
	duplicate  = pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_DUPLICATE
	permission = pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_PERMISSION
	limited    = pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_LIMIT
	unapproved = pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_APPROVAL
	committed  = pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_UNSPECIFIED // no problem

	allowed       = pluginv1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_ALLOWED
	needsApproval = pluginv1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_APPROVAL

	uhd   = "request.4k"
	lease = time.Minute
)

type grants map[string]requestsystem.Grant

// permissions is the test GrantResolver. Tests change what people hold, and
// pause a commit where it asks.
type permissions struct {
	mu     sync.Mutex
	held   map[requestsystem.Person]grants
	pauses chan *pause
}

// pause holds one commit at its permission check, with its locks.
type pause struct {
	entered chan struct{}
	resume  chan struct{}
}

func (p *permissions) ResolveGrants(ctx context.Context, _ pgx.Tx, _ requestsystem.Owner, person requestsystem.Person, _ string) (map[string]requestsystem.Grant, error) {
	select {
	case hold := <-p.pauses:
		close(hold.entered)
		select {
		case <-hold.resume:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	default:
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.held[person], nil
}

func (p *permissions) set(person requestsystem.Person, held grants) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.held[person] = held
}

// world is one plugin with its records and a store on its own pool.
type world struct {
	t     *testing.T
	pool  *pgxpool.Pool
	store *requestsystem.Store
	owner requestsystem.Owner
	perms *permissions
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, perms: &permissions{held: map[requestsystem.Person]grants{}, pauses: make(chan *pause, 1)}}
	w.owner = requestsystem.Owner{PluginID: "test." + uuid.NewString(), CapabilityID: "requests"}
	w.pool, w.store = w.server()
	return w
}

// server is another Silo server: a store with its own connections.
func (w *world) server() (*pgxpool.Pool, *requestsystem.Store) {
	w.t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		w.t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		w.t.Fatal(err)
	}
	// The default follows the machine's CPUs and can use the database up.
	config.MaxConns = 8
	pool, err := pgxpool.NewWithConfig(w.t.Context(), config)
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(pool.Close)
	cipher, err := secret.New(bytes.Repeat([]byte("k"), secret.MinMasterKeyLen))
	if err != nil {
		w.t.Fatal(err)
	}
	return pool, requestsystem.NewStore(pool, cipher, w.perms)
}

func (w *world) exec(query string, args ...any) {
	w.t.Helper()
	if _, err := w.pool.Exec(w.t.Context(), query, args...); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) count(query string, args ...any) int {
	w.t.Helper()
	var n int
	if err := w.pool.QueryRow(w.t.Context(), query, args...).Scan(&n); err != nil {
		w.t.Fatal(err)
	}
	return n
}

// person adds an account with one profile. The account goes with the test.
func (w *world) person(held grants) requestsystem.Person {
	w.t.Helper()
	name := "rs-" + uuid.NewString()
	var id int
	if err := w.pool.QueryRow(w.t.Context(), `INSERT INTO users (username, email, password_hash, role)
		VALUES ($1, $2, 'x', 'user') RETURNING id`, name, name+"@example.test").Scan(&id); err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() {
		if _, err := w.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, id); err != nil {
			w.t.Error(err)
		}
	})
	return w.profile(id, held)
}

func (w *world) profile(account int, held grants) requestsystem.Person {
	w.t.Helper()
	person := requestsystem.Person{AccountID: account, ProfileID: uuid.NewString()}
	w.exec(`INSERT INTO user_profiles (user_id, id, name) VALUES ($1, $2, $2)`, person.AccountID, person.ProfileID)
	w.perms.set(person, held)
	return person
}

func movie(id string) *pluginv1.RequestTitle {
	return &pluginv1.RequestTitle{MediaType: "movie", ExternalIds: map[string]string{"tmdb": id}, Name: "Movie " + id, Year: 2026}
}

// request is a record of movie 1 as a plugin would write it.
func request(phase pluginv1.RequestPhase, permissions ...string) *pluginv1.RequestRecord {
	return &pluginv1.RequestRecord{Title: movie("1"), Phase: phase, Permissions: permissions, Label: phase.String()}
}

// act starts an action the way the server does before it calls the plugin and
// returns the token it would pass on.
func (w *world) act(who requestsystem.Person, kind pluginv1.RequestActionKind, about *pluginv1.RequestRecord) string {
	w.t.Helper()
	key := uuid.NewString()
	start, err := w.store.StartAction(w.t.Context(), w.owner, action(who, kind, about, key), requestsystem.Source{}, lease)
	if err != nil || start.Status != requestsystem.ActionRun {
		w.t.Fatalf("StartAction = %+v, %v; want run", start, err)
	}
	return start.Token
}

func action(who requestsystem.Person, kind pluginv1.RequestActionKind, about *pluginv1.RequestRecord, key string) *pluginv1.RequestActionRequest {
	req := &pluginv1.RequestActionRequest{
		Viewer: &pluginv1.RequestViewer{AccountId: strconv.Itoa(who.AccountID), ProfileId: who.ProfileID},
		Kind:   kind, IdempotencyKey: key,
	}
	if kind == create {
		req.Title = about.GetTitle()
	} else {
		req.RecordId, req.RecordRevision = about.GetId(), about.GetRevision()
	}
	return req
}

func creating(record *pluginv1.RequestRecord) *pluginv1.RequestRecordWrite {
	return &pluginv1.RequestRecordWrite{Write: &pluginv1.RequestRecordWrite_Create{Create: record}}
}

func updating(record *pluginv1.RequestRecord) *pluginv1.RequestRecordWrite {
	return &pluginv1.RequestRecordWrite{Write: &pluginv1.RequestRecordWrite_Update{Update: record}}
}

func deleting(record *pluginv1.RequestRecord) *pluginv1.RequestRecordWrite {
	return &pluginv1.RequestRecordWrite{Write: &pluginv1.RequestRecordWrite_Delete{
		Delete: &pluginv1.RequestRecordRef{Id: record.GetId(), Revision: record.GetRevision()},
	}}
}

// with returns the record as the plugin would send it back in another phase.
func with(record *pluginv1.RequestRecord, phase pluginv1.RequestPhase, permissions ...string) *pluginv1.RequestRecord {
	out := proto.CloneOf(record)
	out.Phase = phase
	if permissions != nil {
		out.Permissions = permissions
	}
	return out
}

func (w *world) commit(token string, writes ...*pluginv1.RequestRecordWrite) (*pluginv1.CommitRequestRecordsResponse, error) {
	return w.store.Commit(w.t.Context(), w.owner, &pluginv1.CommitRequestRecordsRequest{ActToken: token, Writes: writes})
}

// must commits and returns the one record written.
func (w *world) must(token string, write *pluginv1.RequestRecordWrite) *pluginv1.RequestRecord {
	w.t.Helper()
	response, err := w.commit(token, write)
	if err != nil || response.GetProblem() != nil {
		w.t.Fatalf("commit = %v, %v; want it written", response, err)
	}
	return response.GetRecords()[0]
}

// refuse commits and expects this problem, and nothing written.
func (w *world) refuse(want pluginv1.RequestCommitProblemCode, token string, writes ...*pluginv1.RequestRecordWrite) *pluginv1.RequestCommitProblem {
	w.t.Helper()
	response, err := w.commit(token, writes...)
	if err != nil || response.GetProblem().GetCode() != want || len(response.GetRecords()) != 0 {
		w.t.Fatalf("commit = %v, %v; want %s", response, err, want)
	}
	return response.GetProblem()
}

// invalid commits and expects the plugin's fault to be named.
func (w *world) invalid(token string, writes ...*pluginv1.RequestRecordWrite) {
	w.t.Helper()
	response, err := w.commit(token, writes...)
	if _, ok := errors.AsType[*requestsystem.InvalidWriteError](err); !ok {
		w.t.Fatalf("commit = %v, %v; want an invalid write", response, err)
	}
}

func (w *world) closed(want error, token string, writes ...*pluginv1.RequestRecordWrite) {
	w.t.Helper()
	if response, err := w.commit(token, writes...); !errors.Is(err, want) {
		w.t.Fatalf("commit = %v, %v; want %v", response, err, want)
	}
}

// new makes a request for who and returns it.
func (w *world) new(who requestsystem.Person, record *pluginv1.RequestRecord) *pluginv1.RequestRecord {
	w.t.Helper()
	return w.must(w.act(who, create, record), creating(record))
}

func (w *world) get(id string) *pluginv1.RequestRecord {
	w.t.Helper()
	records, err := w.store.GetRecords(w.t.Context(), w.owner, []string{id})
	if err != nil {
		w.t.Fatal(err)
	}
	if len(records) == 0 {
		return nil
	}
	return records[0]
}

func ids(records []*pluginv1.RequestRecord) []string {
	out := make([]string, len(records))
	for i, record := range records {
		out[i] = record.GetId()
	}
	return out
}

// hold makes the next commit that asks for permissions stop there, with the
// locks it has, until the returned pause is resumed.
func (w *world) hold() *pause {
	held := &pause{entered: make(chan struct{}), resume: make(chan struct{})}
	w.perms.pauses <- held
	return held
}

// reached waits until the held commit has got as far as asking, or, with a
// query pattern, until a statement like it waits for a lock. It reports
// whether the commit asked.
func (w *world) reached(held *pause, blocked string) bool {
	w.t.Helper()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	timeout := time.After(20 * time.Second)
	for {
		select {
		case <-held.entered:
			return true
		case <-timeout:
			w.t.Fatal("nothing got as far as its permissions or a lock")
		case <-tick.C:
			if blocked != "" && w.count(`SELECT count(*) FROM pg_stat_activity
				WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE $1`, blocked) > 0 {
				return false
			}
		}
	}
}

// race runs two commits on two servers at once. The first is held at its
// permission check until the second is at the same point or is waiting for a
// lock of the first, so what the first holds, or fails to hold, decides the
// outcome rather than the scheduler. It reports whether both were past their
// locks at once.
func (w *world) race(first, second func(*requestsystem.Store) pluginv1.RequestCommitProblemCode) (outcomes []pluginv1.RequestCommitProblemCode, together bool) {
	w.t.Helper()
	_, other := w.server()
	outcomes = make([]pluginv1.RequestCommitProblemCode, 2)
	var both sync.WaitGroup
	one := w.hold()
	both.Go(func() { outcomes[0] = first(w.store) })
	w.reached(one, "")
	two := w.hold()
	both.Go(func() { outcomes[1] = second(other) })
	together = w.reached(two, "%request_system_%")
	close(one.resume)
	close(two.resume)
	both.Wait()
	slices.Sort(outcomes)
	return outcomes, together
}

// create returns a commit of one new record for race.
func (w *world) create(who requestsystem.Person, record *pluginv1.RequestRecord) func(*requestsystem.Store) pluginv1.RequestCommitProblemCode {
	token := w.act(who, create, record)
	return func(store *requestsystem.Store) pluginv1.RequestCommitProblemCode {
		response, err := store.Commit(w.t.Context(), w.owner, &pluginv1.CommitRequestRecordsRequest{
			ActToken: token, Writes: []*pluginv1.RequestRecordWrite{creating(record)},
		})
		if err != nil {
			w.t.Errorf("commit: %v", err)
		}
		return response.GetProblem().GetCode()
	}
}

func unique(record *pluginv1.RequestRecord, keys ...string) *pluginv1.RequestRecord {
	record.UniqueKeys = keys
	return record
}

func about(record *pluginv1.RequestRecord, title *pluginv1.RequestTitle) *pluginv1.RequestRecord {
	record.Title = title
	return record
}

func basic() grants { return grants{"request": {Level: allowed}} }
