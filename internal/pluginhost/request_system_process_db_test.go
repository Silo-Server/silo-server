package pluginhost_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/go-hclog"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/encoding/protojson"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/pluginhost"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
	"github.com/Silo-Server/silo-server/internal/secret"
)

const requestServerEnv = "SILO_TEST_REQUEST_SERVER"

var requestOwner = requestsystem.Owner{PluginID: "silo.test.requests", CapabilityID: "requests"}

// namedGrants gives an account what the first part of its name says.
type namedGrants struct{}

func (namedGrants) ResolveGrants(ctx context.Context, tx pgx.Tx, _ requestsystem.Owner, person requestsystem.Person, _ string) (map[string]requestsystem.Grant, error) {
	const allowed, approval = pluginv1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_ALLOWED, pluginv1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_APPROVAL
	var name string
	if err := tx.QueryRow(ctx, `SELECT username FROM users WHERE id = $1`, person.AccountID).Scan(&name); err != nil {
		return nil, err
	}
	kind, _, _ := strings.Cut(name, "-")
	return map[string]map[string]requestsystem.Grant{
		"anyone":   {"request": {Level: allowed}},
		"limited":  {"request": {Level: allowed, AccountLimit: &requestsystem.Limit{Requests: 3, Days: 7}}},
		"asks":     {"request": {Level: approval}},
		"approver": {"request.approve": {Level: allowed}},
	}[kind], nil
}

func requestStore(t *testing.T) (*pgxpool.Pool, *requestsystem.Store) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	// The default follows the machine's CPUs and can use the database up.
	config.MaxConns = 8
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	cipher, err := secret.New(bytes.Repeat([]byte("k"), secret.MinMasterKeyLen))
	if err != nil {
		t.Fatal(err)
	}
	return pool, requestsystem.NewStore(pool, cipher, namedGrants{})
}

type serverCall struct {
	ID   int             `json:"id"`
	Work *bool           `json:"work,omitempty"`
	Act  json.RawMessage `json:"act,omitempty"`
}

type serverReply struct {
	ID      int    `json:"id"`
	Record  string `json:"record,omitempty"`
	Refused string `json:"refused,omitempty"`
	Error   string `json:"error,omitempty"`
}

// TestRequestServerProcess is not a test of its own: it is the server that
// TestRequestSystemAcrossServersDB starts twice, with its own database
// connections, plugin installation and plugin process.
func TestRequestServerProcess(t *testing.T) {
	bin := os.Getenv(requestServerEnv)
	if bin == "" {
		t.Skip("started by TestRequestSystemAcrossServersDB")
	}
	_, store := requestStore(t)
	raw, err := exec.Command(bin, "manifest").Output()
	if err != nil {
		t.Fatal(err)
	}
	manifest := &pluginv1.PluginManifest{}
	if err := protojson.Unmarshal(raw, manifest); err != nil {
		t.Fatal(err)
	}
	// Each server has the plugin installed under another ID, as after a
	// reinstall.
	installation := os.Getpid()
	host := pluginhost.NewHost(pluginhost.Config{Logger: hclog.NewNullLogger(), ExitCheckInterval: 10 * time.Millisecond, RequestRecords: store})
	defer func() { _ = host.Shutdown(context.Background()) }()
	var starting sync.Mutex
	plugin := func() (*pluginhost.RequestSystemClient, error) {
		starting.Lock()
		defer starting.Unlock()
		client, err := host.Client(installation)
		if err != nil || !host.Running(installation) {
			if client, err = host.Start(t.Context(), pluginhost.StartRequest{InstallationID: installation, BinaryPath: bin, Manifest: manifest}); err != nil {
				return nil, err
			}
		}
		return client.RequestSystem(requestOwner.CapabilityID)
	}

	var delivering sync.Mutex // guards working, and is held for a whole round
	working := false
	deliver := func() {
		delivering.Lock()
		defer delivering.Unlock()
		if !working {
			return
		}
		client, err := plugin()
		if err == nil {
			_, err = store.DeliverDue(t.Context(), requestOwner, client, false, 2*time.Second)
		}
		if err != nil && t.Context().Err() == nil {
			fmt.Fprintln(os.Stderr, "deliver:", err)
		}
	}
	go func() {
		for t.Context().Err() == nil {
			pause(20 * time.Millisecond)
			deliver()
		}
	}()

	var out sync.Mutex
	reply := func(r serverReply) {
		line, _ := json.Marshal(r)
		out.Lock()
		defer out.Unlock()
		fmt.Printf("reply %s\n", line)
	}
	if _, err := plugin(); err != nil {
		t.Fatal(err)
	}
	reply(serverReply{})
	var calls sync.WaitGroup
	defer calls.Wait()
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		var call serverCall
		if err := json.Unmarshal(in.Bytes(), &call); err != nil {
			t.Fatal(err)
		}
		if call.Work != nil {
			delivering.Lock()
			working = *call.Work
			delivering.Unlock()
			reply(serverReply{ID: call.ID})
			continue
		}
		calls.Go(func() {
			r := serverReply{ID: call.ID}
			defer func() { reply(r) }()
			req := &pluginv1.RequestActionRequest{}
			err := protojson.Unmarshal(call.Act, req)
			var client *pluginhost.RequestSystemClient
			if err == nil {
				client, err = plugin()
			}
			var response *pluginv1.RequestActionResponse
			if err == nil {
				response, err = store.Act(t.Context(), requestOwner, client, req, requestsystem.Source{})
			}
			if err != nil {
				r.Error = err.Error()
				return
			}
			r.Refused = response.GetRefused().GetCode()
			if ids := response.GetDone().GetRecordIds(); len(ids) == 1 {
				r.Record = ids[0]
			}
		})
	}
}

// requestServer is one server process as the test sees it.
type requestServer struct {
	t       *testing.T
	dir     string
	cmd     *exec.Cmd
	in      io.WriteCloser
	mu      sync.Mutex
	next    int
	waiting map[int]chan serverReply
}

func startRequestServer(t *testing.T, plugin []byte, outside string) *requestServer {
	t.Helper()
	s := &requestServer{t: t, dir: t.TempDir(), waiting: map[int]chan serverReply{}}
	bin := filepath.Join(s.dir, "requestplugin")
	if err := os.WriteFile(bin, plugin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.dir, "outside.txt"), []byte(outside), 0o600); err != nil {
		t.Fatal(err)
	}
	s.cmd = exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRequestServerProcess$", "-test.timeout=5m")
	s.cmd.Env = append(os.Environ(), requestServerEnv+"="+bin, "TMPDIR="+t.TempDir())
	var err error
	if s.in, err = s.cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	stdout, err := s.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	ready := s.expect()
	if err := s.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = s.in.Close()
		_ = s.cmd.Wait()
	})
	go func() {
		lines := bufio.NewScanner(stdout)
		for lines.Scan() {
			line, ok := strings.CutPrefix(lines.Text(), "reply ")
			var r serverReply
			if !ok || json.Unmarshal([]byte(line), &r) != nil {
				continue
			}
			s.mu.Lock()
			if ch := s.waiting[r.ID]; ch != nil {
				ch <- r
			}
			s.mu.Unlock()
		}
		// The process is gone: nobody else gets an answer.
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, ch := range s.waiting {
			select {
			case ch <- serverReply{Error: "server gone"}:
			default:
			}
		}
	}()
	if r := <-ready; r.Error != "" {
		t.Fatal(r.Error)
	}
	return s
}

func (s *requestServer) expect() chan serverReply {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch := make(chan serverReply, 1)
	s.waiting[s.next] = ch
	s.next++
	return ch
}

func (s *requestServer) call(call serverCall) serverReply {
	s.mu.Lock()
	call.ID = s.next
	ch := make(chan serverReply, 1)
	s.waiting[call.ID] = ch
	s.next++
	line, _ := json.Marshal(call)
	_, err := s.in.Write(append(line, '\n'))
	s.mu.Unlock()
	if err != nil {
		return serverReply{Error: err.Error()}
	}
	return <-ch
}

func (s *requestServer) work(on bool) { s.call(serverCall{Work: &on}) }

func (s *requestServer) act(req *pluginv1.RequestActionRequest) serverReply {
	raw, err := protojson.Marshal(req)
	if err != nil {
		return serverReply{Error: err.Error()}
	}
	return s.call(serverCall{Act: raw})
}

// crash makes the server's plugin exit when it next gets to point.
func (s *requestServer) crash(point string) {
	s.t.Helper()
	if err := os.WriteFile(filepath.Join(s.dir, point), nil, 0o600); err != nil {
		s.t.Fatal(err)
	}
}

func (s *requestServer) crashed(point string) bool {
	_, err := os.Stat(filepath.Join(s.dir, point))
	return os.IsNotExist(err)
}

// orders is the outside service. It takes an order as often as it is sent.
type orders struct {
	mu   sync.Mutex
	sent map[string]int
}

func (o *orders) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/orders/")
	o.mu.Lock()
	defer o.mu.Unlock()
	if r.Method == http.MethodPost {
		o.sent[id]++
	} else if o.sent[id] == 0 {
		http.NotFound(w, r)
	}
}

func (o *orders) counts() map[string]int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return maps.Clone(o.sent)
}

// pause waits between two looks at another process, which signals nothing.
func pause(d time.Duration) {
	time.Sleep(d) //nolint:forbidigo // the other process has nothing to wait on
}

// Two servers with a plugin each share the requests. Whoever dies, and
// whenever, a title is ordered once, a limit holds, and nothing is lost.
func TestRequestSystemAcrossServersDB(t *testing.T) { //nolint:funlen,gocyclo // one story on two servers, told in order
	pool, store := requestStore(t)
	bin := filepath.Join(t.TempDir(), "requestplugin")
	if out, err := exec.Command("go", "build", "-o", bin, "./testdata/requestplugin").CombinedOutput(); err != nil {
		t.Fatalf("build the plugin: %v\n%s", err, out)
	}
	plugin, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	service := &orders{sent: map[string]int{}}
	outside := httptest.NewServer(service)
	defer outside.Close()
	one, two := startRequestServer(t, plugin, outside.URL), startRequestServer(t, plugin, outside.URL)

	account := func(kind string) requestsystem.Person {
		t.Helper()
		name, person := kind+"-"+uuid.NewString(), requestsystem.Person{ProfileID: uuid.NewString()}
		if err := pool.QueryRow(t.Context(), `INSERT INTO users (username, email, password_hash, role)
			VALUES ($1, $2, 'x', 'user') RETURNING id`, name, name+"@example.test").Scan(&person.AccountID); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, person.AccountID) })
		if _, err := pool.Exec(t.Context(), `INSERT INTO user_profiles (user_id, id, name) VALUES ($1, $2, $2)`, person.AccountID, person.ProfileID); err != nil {
			t.Fatal(err)
		}
		return person
	}
	viewer := func(who requestsystem.Person) *pluginv1.RequestViewer {
		return &pluginv1.RequestViewer{AccountId: strconv.Itoa(who.AccountID), ProfileId: who.ProfileID}
	}
	movie := rand.IntN(1 << 30)
	create := func(who requestsystem.Person) *pluginv1.RequestActionRequest {
		movie++
		id := strconv.Itoa(movie)
		return &pluginv1.RequestActionRequest{
			Viewer: viewer(who), ActionId: "create", Kind: pluginv1.RequestActionKind_REQUEST_ACTION_KIND_CREATE, IdempotencyKey: uuid.NewString(),
			Title: &pluginv1.RequestTitle{MediaType: "movie", ExternalIds: map[string]string{"tmdb": id}, Name: "Movie " + id, Year: 2026},
		}
	}
	read := func(id string) *pluginv1.RequestRecord {
		t.Helper()
		records, err := store.GetRecords(t.Context(), requestOwner, []string{id})
		if err != nil {
			t.Fatal(err)
		}
		if len(records) == 0 {
			return nil
		}
		return records[0]
	}
	// delivered waits until every request is done and checks that each was
	// ordered once.
	delivered := func(ids ...string) {
		t.Helper()
		deadline := time.Now().Add(40 * time.Second)
		for _, id := range ids {
			for read(id).GetPhase() != pluginv1.RequestPhase_REQUEST_PHASE_DONE {
				if time.Now().After(deadline) {
					t.Fatalf("request never finished: %v", read(id))
				}
				pause(20 * time.Millisecond)
			}
			if n := service.counts()[id]; n != 1 {
				t.Errorf("request %s was ordered %d times", id, n)
			}
		}
	}
	outcomes := func(requests map[*requestServer][]*pluginv1.RequestActionRequest) (made []string, refused map[string]int) {
		t.Helper()
		var mu sync.Mutex
		var all sync.WaitGroup
		refused = map[string]int{}
		for server, list := range requests {
			for _, req := range list {
				all.Go(func() {
					r := server.act(req)
					mu.Lock()
					defer mu.Unlock()
					switch {
					case r.Error != "":
						t.Errorf("act: %s", r.Error)
					case r.Refused != "":
						refused[r.Refused]++
					default:
						made = append(made, r.Record)
					}
				})
			}
		}
		all.Wait()
		return made, refused
	}
	many := func(who requestsystem.Person, n int) []*pluginv1.RequestActionRequest {
		out := make([]*pluginv1.RequestActionRequest, n)
		for i := range out {
			out[i] = create(who)
		}
		return out
	}

	limited := account("limited")
	made, refused := outcomes(map[*requestServer][]*pluginv1.RequestActionRequest{one: many(limited, 8), two: many(limited, 8)})
	if len(made) != 3 || refused["limit"] != 13 {
		t.Fatalf("a limit of 3 let %d through; refused %v", len(made), refused)
	}
	all := made

	// The same titles, asked for on both servers by two people at once.
	first, second := account("anyone"), account("anyone")
	mine := many(first, 8)
	theirs := make([]*pluginv1.RequestActionRequest, len(mine))
	for i, req := range mine {
		theirs[i] = &pluginv1.RequestActionRequest{Viewer: viewer(second), ActionId: req.ActionId, Kind: req.Kind, IdempotencyKey: uuid.NewString(), Title: req.Title}
	}
	made, refused = outcomes(map[*requestServer][]*pluginv1.RequestActionRequest{one: mine, two: theirs})
	if len(made) != 8 || refused["duplicate"] != 8 {
		t.Fatalf("8 titles asked for twice made %d requests; refused %v", len(made), refused)
	}
	all = append(all, made...)
	one.work(true)
	two.work(true)
	delivered(all...)

	// The plugin dies after its commit. The person hears of the request, and
	// asking again with the same key on the other server finds it.
	one.crash("die-after-commit")
	lost := create(first)
	r := one.act(lost)
	if r.Record == "" || !one.crashed("die-after-commit") {
		t.Fatalf("request whose plugin died after the commit = %+v", r)
	}
	if again := two.act(lost); again.Record != r.Record {
		t.Fatalf("repeated key = %+v, want record %s", again, r.Record)
	}
	delivered(r.Record)

	// It dies just before and just after ordering, with nobody to take over.
	two.work(false)
	for _, point := range []string{"die-before-order", "die-after-order"} {
		one.crash(point)
		// The server may not have noticed yet that its plugin died last time,
		// and answers with an error then. Asking again with the same key works.
		req := create(first)
		r := one.act(req)
		for deadline := time.Now().Add(10 * time.Second); r.Error != "" && time.Now().Before(deadline); r = one.act(req) {
			pause(10 * time.Millisecond)
		}
		if r.Record == "" {
			t.Fatalf("request on a server whose plugin is about to %s = %+v", point, r)
		}
		delivered(r.Record)
		if !one.crashed(point) {
			t.Fatalf("the plugin never got to %s", point)
		}
	}
	two.work(true)

	// Nobody orders what still needs approval, and only an approver approves.
	asks, approver := account("asks"), account("approver")
	pending := two.act(create(asks)).Record
	pause(300 * time.Millisecond)
	record := read(pending)
	if record.GetApproval() != pluginv1.RequestApproval_REQUEST_APPROVAL_PENDING || service.counts()[pending] != 0 {
		t.Fatalf("a request nobody approved was ordered %d times: %v", service.counts()[pending], record)
	}
	approve := func(who requestsystem.Person) serverReply {
		return one.act(&pluginv1.RequestActionRequest{
			Viewer: viewer(who), ActionId: "approve", Kind: pluginv1.RequestActionKind_REQUEST_ACTION_KIND_APPROVE,
			RecordId: pending, RecordRevision: read(pending).GetRevision(), IdempotencyKey: uuid.NewString(),
		})
	}
	if r := approve(asks); r.Refused != "permission" {
		t.Fatalf("approving one's own request = %+v, want permission", r)
	}
	if r := approve(approver); r.Record != pending {
		t.Fatalf("approve = %+v", r)
	}
	delivered(pending)

	// A whole server is killed at work, and an account is deleted meanwhile.
	leaving := account("anyone")
	before := len(service.counts())
	made, _ = outcomes(map[*requestServer][]*pluginv1.RequestActionRequest{one: many(first, 25), two: many(second, 25)})
	gone, _ := outcomes(map[*requestServer][]*pluginv1.RequestActionRequest{one: many(leaving, 10)})
	for len(service.counts()) < before+10 {
		pause(time.Millisecond)
	}
	if err := one.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `DELETE FROM users WHERE id = $1`, leaving.AccountID); err != nil {
		t.Fatal(err)
	}
	delivered(made...)
	for _, id := range gone {
		if record := read(id); record != nil {
			t.Fatalf("a deleted account still has %v", record)
		}
		if n := service.counts()[id]; n > 1 {
			t.Errorf("request %s was ordered %d times", id, n)
		}
	}
	delivered(two.act(create(second)).Record)
}
