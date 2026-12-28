package requestsystem_test

import (
	"context"
	"errors"
	"maps"
	"net"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	grpccodes "google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/pluginhost"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
)

func past() *timestamppb.Timestamp { return timestamppb.New(time.Now().Add(-time.Minute)) }

func refusal() *pluginv1.RequestActionResponse {
	return &pluginv1.RequestActionResponse{Result: &pluginv1.RequestActionResponse_Refused{
		Refused: &pluginv1.RequestRefused{Code: "no", Message: "No."},
	}}
}

func finished(message string, records ...string) *pluginv1.RequestActionResponse {
	return &pluginv1.RequestActionResponse{Result: &pluginv1.RequestActionResponse_Done{
		Done: &pluginv1.RequestDone{RecordIds: records, Message: message},
	}}
}

// The plugin's commit went through and the server died before anyone heard:
// the key answers with what was committed and the plugin is not asked again.
func TestRepeatedKeyAfterACrashDB(t *testing.T) {
	w := newWorld(t)
	var posted []string
	w.store.UseNotifications(func(_ context.Context, before, after *pluginv1.RequestRecord) {
		posted = append(posted, after.GetId())
	})
	who := w.person(basic())
	_, other := w.server()
	key := uuid.NewString()
	act := action(who, create, request(waiting), key)
	start := func(req *pluginv1.RequestActionRequest) requestsystem.ActionStart {
		t.Helper()
		start, err := other.StartAction(t.Context(), w.owner, req, requestsystem.Source{}, lease)
		if err != nil {
			t.Fatal(err)
		}
		return start
	}

	if got, err := other.Answered(t.Context(), w.owner, act, requestsystem.Source{}); got != nil || err != nil {
		t.Fatalf("the answer of an action nobody took = %v, %v", got, err)
	}
	slow := start(act)
	if slow.Status != requestsystem.ActionRun {
		t.Fatalf("first call = %+v, want run", slow)
	}
	if got := start(act); got.Status != requestsystem.ActionRunning {
		t.Fatalf("repeated call while the first is answered = %+v, want running", got)
	}
	if got, err := other.Answered(t.Context(), w.owner, act, requestsystem.Source{}); got != nil || err != nil {
		t.Fatalf("the answer while the first call runs = %v, %v", got, err)
	}
	// Died before the commit: once its time is up, another server may.
	expire := `UPDATE request_system_actions SET lease_until = now() WHERE idempotency_key = $1`
	w.exec(expire, key)
	rerun := start(act)
	if rerun.Status != requestsystem.ActionRun {
		t.Fatalf("call after the first server died = %+v, want run", rerun)
	}
	token := rerun.Token
	// The first server's plugin was only slow: its call is over.
	w.closed(requestsystem.ErrActionClosed, slow.Token, creating(request(waiting)))

	record := request(waiting)
	record.Data = []byte("intent")
	first := w.must(token, creating(record))
	// The reply was lost and the plugin sends the same commit again.
	if again := w.must(token, creating(record)); !proto.Equal(first, again) {
		t.Fatalf("repeated commit = %v, want the first result %v", again, first)
	}
	// Both servers' plugins got as far as a commit; they differ in detail.
	w.closed(requestsystem.ErrActionCommitted, token, creating(request(attention)))

	// Died after the commit.
	want := finished("", first.GetId())
	if got := start(act); got.Status != requestsystem.ActionAnswered || !proto.Equal(got.Response, want) {
		t.Fatalf("call after the commit = %+v, want the committed record", got)
	}
	w.exec(expire, key)
	if got := start(act); got.Status != requestsystem.ActionAnswered || !proto.Equal(got.Response, want) {
		t.Fatalf("late call after the commit = %+v, want the committed record", got)
	}
	if n := w.count(`SELECT count(*) FROM request_system_records WHERE plugin_id = $1`, w.owner.PluginID); n != 1 {
		t.Fatalf("%d records for one action", n)
	}
	if !slices.Equal(posted, []string{first.GetId()}) {
		t.Fatalf("posted %v, want only the committed request once", posted)
	}
	// The same try, when TMDB says something else about the title by now.
	later := proto.CloneOf(act)
	later.Title.Name, later.TitleSeasons = "Renamed", []*pluginv1.RequestTitleSeason{{Number: 9}}
	later.TitleFacts = &pluginv1.RequestTitleFacts{OriginalLanguage: "ja"}
	later.Rules = []*pluginv1.RequestRule{{Id: "made since"}}
	if got, err := other.Answered(t.Context(), w.owner, later, requestsystem.Source{}); err != nil || !proto.Equal(got, want) {
		t.Fatalf("its answer = %v, %v; want %v", got, err, want)
	}

	if _, err := other.StartAction(t.Context(), w.owner, action(who, create, about(request(waiting), movie("2")), key), requestsystem.Source{}, lease); !errors.Is(err, requestsystem.ErrKeyReused) {
		t.Fatalf("key used for another title = %v, want ErrKeyReused", err)
	}
	if _, err := other.Answered(t.Context(), w.owner, action(who, create, about(request(waiting), movie("2")), key), requestsystem.Source{}); !errors.Is(err, requestsystem.ErrKeyReused) {
		t.Fatalf("the answer for another title = %v, want ErrKeyReused", err)
	}
	// Someone else's key is their own, and tells them nothing about this one.
	if got := start(action(w.person(basic()), create, request(waiting), key)); got.Status != requestsystem.ActionRun {
		t.Fatalf("another person's use of the key = %+v, want run", got)
	}
	// The result is kept for a while, not for good.
	w.exec(`UPDATE request_system_actions SET expires_at = now() WHERE idempotency_key = $1`, key)
	if got, err := other.Answered(t.Context(), w.owner, act, requestsystem.Source{}); got != nil || err != nil {
		t.Fatalf("an answer past its lifetime = %v, %v", got, err)
	}
	if got, err := other.Answered(t.Context(), w.owner, action(who, create, about(request(waiting), movie("2")), key), requestsystem.Source{}); got != nil || err != nil {
		t.Fatalf("the key for another title past its lifetime = %v, %v; want it free", got, err)
	}
	if got := start(act); got.Status != requestsystem.ActionRun {
		t.Fatalf("call after the result's lifetime = %+v, want run", got)
	}
}

// The first answer is the answer, and a commit outranks a failure to say so.
// A repeated request for a title the plugin finds is told by the IDs the client
// sent, whatever the plugin knew beside them, also when one of them is TMDB's.
func TestRepeatedRequestForAFoundTitleDB(t *testing.T) {
	w := newWorld(t)
	who, key := w.person(basic()), uuid.NewString()
	asked := map[string]string{"tmdb": "10", "house": "a"}
	sent := request(waiting)
	sent.Title = &pluginv1.RequestTitle{MediaType: "collection", ExternalIds: asked}
	found := request(waiting)
	found.Title = &pluginv1.RequestTitle{MediaType: "collection", ExternalIds: map[string]string{"tmdb": "10", "house": "a", "other": "b"}, Name: "Collection"}

	start, err := w.store.StartAction(t.Context(), w.owner, action(who, create, found, key), requestsystem.Source{AskedIDs: asked}, lease)
	if err != nil {
		t.Fatal(err)
	}
	made := w.must(start.Token, creating(found))
	got, err := w.store.Answered(t.Context(), w.owner, action(who, create, sent, key), requestsystem.Source{})
	if err != nil || !slices.Equal(got.GetDone().GetRecordIds(), []string{made.GetId()}) {
		t.Fatalf("a repeated request = %v, %v; want the first one's answer", got, err)
	}
	sent.Title.ExternalIds = map[string]string{"tmdb": "10", "house": "z"}
	if _, err := w.store.Answered(t.Context(), w.owner, action(who, create, sent, key), requestsystem.Source{}); !errors.Is(err, requestsystem.ErrKeyReused) {
		t.Fatalf("another title under the same key = %v", err)
	}
}

func TestFinishActionKeepsTheFirstResultDB(t *testing.T) {
	w := newWorld(t)
	who := w.person(basic())
	finish := func(key string, response, want *pluginv1.RequestActionResponse) {
		t.Helper()
		got, err := w.store.FinishAction(t.Context(), w.owner, key, response)
		if err != nil || !proto.Equal(got, want) {
			t.Fatalf("FinishAction = %v, %v; want %v", got, err, want)
		}
	}
	answered := w.act(who, create, request(waiting))
	finish(answered, refusal(), refusal())
	over := func(token string) {
		t.Helper()
		if _, err := w.store.FinishAction(t.Context(), w.owner, token, finished("late")); !errors.Is(err, requestsystem.ErrActionClosed) {
			t.Fatalf("a second answer = %v, want ErrActionClosed", err)
		}
	}
	over(answered)
	failed := w.act(who, create, request(waiting))
	finish(failed, nil, nil)
	over(failed)

	for _, first := range []*pluginv1.RequestActionResponse{nil, refusal(), finished("Requested.")} {
		key := w.act(who, create, request(waiting))
		record := w.must(key, creating(request(waiting)))
		want := finished("", record.GetId())
		if first.GetDone() != nil {
			want = first
		}
		finish(key, first, want)
		over(key)
	}
}

// Two servers get one key at the same moment: one runs it.
func TestConcurrentKeyRunsOnceDB(t *testing.T) {
	w := newWorld(t)
	who := w.person(basic())
	act := action(who, create, request(waiting), uuid.NewString())
	var all sync.WaitGroup
	runs := make([]requestsystem.ActionStatus, 8)
	for i := range runs {
		_, store := w.server()
		all.Go(func() {
			start, err := store.StartAction(t.Context(), w.owner, act, requestsystem.Source{}, lease)
			if err != nil {
				t.Errorf("start: %v", err)
			}
			runs[i] = start.Status
			// The key and an empty token are not what the call was given.
			token := start.Token
			if start.Status != requestsystem.ActionRun {
				token = act.GetIdempotencyKey()
			}
			_, err = store.Commit(t.Context(), w.owner, &pluginv1.CommitRequestRecordsRequest{
				ActToken: token, Writes: []*pluginv1.RequestRecordWrite{creating(request(waiting))},
			})
			if start.Status != requestsystem.ActionRun && errors.Is(err, requestsystem.ErrActionClosed) {
				return
			}
			if err != nil {
				t.Errorf("commit: %v", err)
			}
		})
	}
	all.Wait()
	if n := len(slices.DeleteFunc(slices.Clone(runs), func(s requestsystem.ActionStatus) bool { return s != requestsystem.ActionRun })); n != 1 {
		t.Errorf("%d servers run one action: %v", n, runs)
	}
	if n := w.count(`SELECT count(*) FROM request_system_records WHERE plugin_id = $1`, w.owner.PluginID); n != 1 {
		t.Fatalf("%d records for one action", n)
	}
}

// One server gets a due record, a dead server's comes back, and only the
// server that holds it can finish it.
func TestDueClaimsDB(t *testing.T) {
	w := newWorld(t)
	who := w.person(basic())
	_, other := w.server()
	due := request(waiting)
	due.DueAt = past()
	record := w.new(who, due)
	later := about(request(waiting), movie("2"))
	later.DueAt = timestamppb.New(time.Now().Add(time.Hour))
	w.new(who, later)

	claim := func(store *requestsystem.Store) []requestsystem.DueRecord {
		t.Helper()
		claimed, err := store.ClaimDue(t.Context(), w.owner, 10, lease)
		if err != nil {
			t.Fatal(err)
		}
		return claimed
	}
	finish := func(claimed []requestsystem.DueRecord) {
		t.Helper()
		if err := w.store.FinishDue(t.Context(), w.owner, claimed); err != nil {
			t.Fatal(err)
		}
	}
	first := claim(w.store)
	if len(first) != 1 || first[0].ID != record.GetId() || first[0].Revision != record.GetRevision() || !first[0].DueAt.Equal(record.GetDueAt().AsTime()) {
		t.Fatalf("claimed %+v, want the one due record", first)
	}
	if again := claim(other); len(again) != 0 {
		t.Fatalf("a claimed record went to a second server: %+v", again)
	}
	// The first server is gone; its claim runs out.
	w.exec(`UPDATE request_system_records SET claimed_until = now() WHERE id = $1`, record.GetId())
	second := claim(other)
	if len(second) != 1 || !second[0].DueAt.Equal(first[0].DueAt) {
		t.Fatalf("after the lease = %+v, want the same event again", second)
	}
	finish(first)
	if w.get(record.GetId()).GetDueAt() == nil {
		t.Fatal("a server that lost its claim finished the record")
	}

	// The plugin writes the record without touching due_at: still claimed.
	record = w.must("", updating(with(w.get(record.GetId()), waiting)))
	if again := claim(w.store); len(again) != 0 {
		t.Fatalf("a write gave up the claim: %+v", again)
	}
	// It sets the next time: the old delivery cannot clear it.
	next := with(record, waiting)
	next.DueAt = timestamppb.New(time.Now().Add(-time.Second))
	record = w.must("", updating(next))
	finish(second)
	third := claim(w.store)
	if len(third) != 1 || !third[0].DueAt.Equal(record.GetDueAt().AsTime()) {
		t.Fatalf("claimed %+v, want the new time", third)
	}
	finish(third)
	if now := w.get(record.GetId()); now.GetDueAt() != nil || now.GetRevision() != record.GetRevision() {
		t.Fatalf("a finished record = %v, want no due time and the same revision", now)
	}
}

// A record that stops the plugin takes the others down with it once. After
// that, those come one by one, and new ones first.
func TestUnfinishedRecordsComeAloneDB(t *testing.T) {
	w := newWorld(t)
	who := w.person(basic())
	add := func(id string, ago time.Duration) string {
		record := about(request(waiting), movie(id))
		record.DueAt = timestamppb.New(time.Now().Add(-ago))
		return w.new(who, record).GetId()
	}
	bad := add("1", 3*time.Hour)
	// What PostgreSQL knows of the table on a server with its first request:
	// for one record it plans the claim differently.
	w.exec(`VACUUM (ANALYZE) request_system_records`)
	good := add("2", 2*time.Hour)
	claim := func() (ids []string) {
		t.Helper()
		claimed, err := w.store.ClaimDue(t.Context(), w.owner, 10, lease)
		if err != nil {
			t.Fatal(err)
		}
		for _, record := range claimed {
			ids = append(ids, record.ID)
		}
		slices.Sort(ids)
		return ids
	}
	both := []string{bad, good}
	slices.Sort(both)
	if got := claim(); !slices.Equal(got, both) {
		t.Fatalf("claimed %v, want both", got)
	}
	w.exec(`UPDATE request_system_records SET claimed_until = now() WHERE id = ANY($1)`, both)
	fresh := add("3", time.Hour)
	for _, want := range [][]string{{fresh}, {bad}, {good}, nil} {
		if got := claim(); !slices.Equal(got, want) {
			t.Fatalf("claimed %v, want %v", got, want)
		}
	}
}

func TestDeletedPeopleTakeTheirRecordsDB(t *testing.T) {
	w := newWorld(t)
	parent := w.person(basic())
	child := w.profile(parent.AccountID, basic())
	kept := w.new(parent, unique(request(waiting), "parent"))
	gone := w.new(child, unique(request(waiting), "child"))
	open := w.act(child, create, request(waiting))

	left := func() []int {
		t.Helper()
		var out []int
		for _, table := range []string{"records", "keys", "actions", "usage"} {
			out = append(out, w.count(`SELECT count(*) FROM request_system_`+table+` WHERE plugin_id = $1`, w.owner.PluginID))
		}
		return out
	}
	w.exec(`DELETE FROM user_profiles WHERE user_id = $1 AND id = $2`, child.AccountID, child.ProfileID)
	if w.get(gone.GetId()) != nil || w.get(kept.GetId()) == nil {
		t.Fatal("deleting a profile must delete its records and no others")
	}
	w.closed(requestsystem.ErrActionClosed, open, creating(request(waiting)))
	w.refuse(stale, "", updating(with(gone, working)))
	// The slot it used stays used (TestLimitSlotsDB).
	if got, want := left(), []int{1, 1, 1, 2}; !reflect.DeepEqual(got, want) {
		t.Fatalf("records, keys, actions, usage = %v, want %v", got, want)
	}
	w.exec(`DELETE FROM users WHERE id = $1`, parent.AccountID)
	if got, want := left(), []int{0, 0, 0, 0}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after deleting the account: records, keys, actions, usage = %v", got)
	}
}

// plugin is the host service as a running plugin installation reaches it.
func (w *world) plugin(owner requestsystem.Owner) pluginv1.RequestSystemHostClient {
	w.t.Helper()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	pluginv1.RegisterRequestSystemHostServer(server, pluginhost.NewRequestSystemHostServer(w.store, owner, nil))
	go func() { _ = server.Serve(listener) }()
	w.t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("passthrough:///host", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { _ = conn.Close() })
	return pluginv1.NewRequestSystemHostClient(conn)
}

// Over the real service: a plugin finds its records, with their data, after
// it was uninstalled and installed again, and another plugin finds nothing.
func TestRecordsBelongToThePluginDB(t *testing.T) {
	w := newWorld(t)
	who := w.person(basic())
	install := func() {
		t.Helper()
		w.exec(`INSERT INTO plugin_installations (plugin_id, version, install_path, enabled, update_policy, kind)
			VALUES ($1, '1', $1, true, 'manual', 'plugin')`, w.owner.PluginID)
	}
	uninstall := func() { w.exec(`DELETE FROM plugin_installations WHERE plugin_id = $1`, w.owner.PluginID) }
	install()
	t.Cleanup(func() {
		_, _ = w.pool.Exec(context.Background(), `DELETE FROM plugin_installations WHERE plugin_id = $1`, w.owner.PluginID)
	})

	record := unique(request(waiting), "movie:1")
	record.Data = []byte{0, 1, 2, 0xff}
	record.Parts = []*pluginv1.RequestPart{{Label: "4K", Phase: working, Done: 1 << 40, Total: 1 << 41}}
	record.Actions = []*pluginv1.RequestAction{{Id: "cancel", Kind: cancel, Label: "Cancel"}}
	mine := w.plugin(w.owner)
	written, err := mine.CommitRequestRecords(t.Context(), &pluginv1.CommitRequestRecordsRequest{
		ActToken: w.act(who, create, record), Writes: []*pluginv1.RequestRecordWrite{creating(record)},
	})
	if err != nil || written.GetProblem() != nil {
		t.Fatalf("commit = %v, %v", written, err)
	}
	stored := written.GetRecords()[0]
	uninstall()
	install()

	byID := &pluginv1.GetRequestRecordsRequest{Ids: []string{"unknown", stored.GetId()}}
	got, err := w.plugin(w.owner).GetRequestRecords(t.Context(), byID)
	if err != nil || len(got.GetRecords()) != 1 || !proto.Equal(got.GetRecords()[0], stored) || !slices.Equal(got.GetRecords()[0].GetData(), record.GetData()) {
		t.Fatalf("after a reinstall = %v, %v; want %v", got, err, stored)
	}
	if n := w.count(`SELECT count(*) FROM request_system_records WHERE id = $1 AND position('\x000102ff'::bytea IN data) > 0`, stored.GetId()); n != 0 {
		t.Fatal("private data is stored in plaintext")
	}

	byKey := &pluginv1.FindRequestRecordsRequest{By: &pluginv1.FindRequestRecordsRequest_UniqueKey{UniqueKey: "movie:1"}}
	byTitle := &pluginv1.FindRequestRecordsRequest{By: &pluginv1.FindRequestRecordsRequest_Title{Title: movie("1")}}
	for _, owner := range []requestsystem.Owner{
		{PluginID: "test.other", CapabilityID: w.owner.CapabilityID}, {PluginID: w.owner.PluginID, CapabilityID: "other"},
	} {
		theirs := w.plugin(owner)
		// Each lists what is its own, however it asks, when both have some.
		copied := "copy-" + uuid.NewString()
		w.exec(`INSERT INTO request_system_records SELECT (jsonb_populate_record(r, jsonb_build_object(
			'id', $2::text, 'plugin_id', $3::text, 'capability_id', $4::text, 'data', ''))).* FROM request_system_records r WHERE r.id = $1`,
			stored.GetId(), copied, owner.PluginID, owner.CapabilityID)
		for lister, want := range map[pluginv1.RequestSystemHostClient]string{mine: stored.GetId(), theirs: copied} {
			for _, open := range []bool{false, true} {
				got, err := lister.ListRequestRecords(t.Context(), &pluginv1.ListRequestRecordsRequest{OpenOnly: open})
				if err != nil || !slices.Equal(ids(got.GetRecords()), []string{want}) {
					t.Fatalf("listed %v, %v; want only %s", ids(got.GetRecords()), err, want)
				}
			}
		}
		w.exec(`DELETE FROM request_system_records WHERE id = $1`, copied)
		if got, err := theirs.GetRequestRecords(t.Context(), byID); err != nil || len(got.GetRecords()) != 0 {
			t.Fatalf("%v read another plugin's record: %v, %v", owner, got, err)
		}
		for _, find := range []*pluginv1.FindRequestRecordsRequest{byKey, byTitle} {
			if got, err := theirs.FindRequestRecords(t.Context(), find); err != nil || len(got.GetRecords()) != 0 {
				t.Fatalf("%v found another plugin's record: %v, %v", owner, got, err)
			}
		}
		for _, write := range []*pluginv1.RequestRecordWrite{updating(with(stored, ended)), deleting(stored)} {
			got, err := theirs.CommitRequestRecords(t.Context(), &pluginv1.CommitRequestRecordsRequest{Writes: []*pluginv1.RequestRecordWrite{write}})
			if err != nil || got.GetProblem().GetCode() != stale {
				t.Fatalf("%v wrote another plugin's record: %v, %v", owner, got, err)
			}
		}
		// With the key of an action another plugin is answering.
		_, err := theirs.CommitRequestRecords(t.Context(), &pluginv1.CommitRequestRecordsRequest{
			ActToken: w.act(who, create, request(waiting)), Writes: []*pluginv1.RequestRecordWrite{creating(request(waiting))},
		})
		if status.Code(err) != grpccodes.FailedPrecondition {
			t.Fatalf("%v answered another plugin's action: %v", owner, err)
		}
	}
	if now := w.get(stored.GetId()); !proto.Equal(now, stored) {
		t.Fatalf("another plugin changed the record to %v", now)
	}

	// Data copied to another row does not open, and the record is not handed
	// back without it.
	other := w.new(who, request(waiting))
	w.exec(`UPDATE request_system_records SET data = (SELECT data FROM request_system_records WHERE id = $1) WHERE id = $2`, stored.GetId(), other.GetId())
	if got, err := mine.GetRequestRecords(t.Context(), &pluginv1.GetRequestRecordsRequest{Ids: []string{other.GetId()}}); status.Code(err) != grpccodes.Internal {
		t.Fatalf("read with another record's data = %v, %v; want it refused", got, err)
	}
}

// A plugin has to reach every request for a title once: here 250 of them, made
// at the same moment, one of which changes between two pages.
func TestFindRecordsPagesDB(t *testing.T) {
	w := newWorld(t)
	first := w.new(w.person(basic()), request(waiting))
	w.exec(`INSERT INTO request_system_records
		SELECT (jsonb_populate_record(r, jsonb_build_object('id', 'copy-' || n))).*
		FROM request_system_records r, generate_series(1, 249) n WHERE r.id = $1`, first.GetId())
	host := pluginhost.NewRequestSystemHostServer(w.store, w.owner, nil)
	req := &pluginv1.FindRequestRecordsRequest{By: &pluginv1.FindRequestRecordsRequest_Title{Title: movie("1")}}
	var found []string
	for page := 1; ; page++ {
		resp, err := host.FindRequestRecords(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		found = append(found, ids(resp.GetRecords())...)
		if req.PageToken = resp.GetNextPageToken(); req.PageToken == "" {
			break
		}
		if page == 1 {
			w.must("", updating(with(w.get(found[0]), ended)))
		}
	}
	slices.Sort(found)
	if n := len(slices.Compact(found)); n != 250 || len(found) != 250 {
		t.Fatalf("read %d records, %d of them different; want 250", len(found), n)
	}
	req.PageToken = "made up"
	if _, err := host.FindRequestRecords(t.Context(), req); status.Code(err) != grpccodes.InvalidArgument {
		t.Fatalf("a made-up token = %v, want InvalidArgument", err)
	}

	// Listing reads on the same way. One of them ended above.
	for _, tc := range []struct {
		open bool
		want int
	}{{false, 250}, {true, 249}} {
		list, listed := &pluginv1.ListRequestRecordsRequest{OpenOnly: tc.open}, map[string]bool{}
		for more := true; more; more = list.PageToken != "" {
			resp, err := host.ListRequestRecords(t.Context(), list)
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range ids(resp.GetRecords()) {
				listed[id] = true
			}
			list.PageToken = resp.GetNextPageToken()
		}
		if len(listed) != tc.want {
			t.Errorf("listed %d records with open only %v, want %d", len(listed), tc.open, tc.want)
		}
	}
}

func TestListsAndTitlesDB(t *testing.T) {
	w := newWorld(t)
	parent := w.person(grants{"request": {Level: needsApproval}})
	child := w.profile(parent.AccountID, basic())
	other := w.person(basic())
	var all []string // newest first
	add := func(who requestsystem.Person, record *pluginv1.RequestRecord) *pluginv1.RequestRecord {
		record.Data = []byte("private")
		record = w.new(who, record)
		all = append([]string{record.GetId()}, all...)
		return record
	}
	canceled := add(parent, request(waiting))
	first := add(parent, about(request(waiting), movie("2")))
	kid := add(child, about(request(waiting), movie("3")))
	stranger := add(other, request(waiting))
	canceled = w.must("", updating(with(canceled, ended)))

	late := w.must("", updating(with(w.new(other, request(waiting)), ended)))
	found, _, err := w.store.FindRecords(t.Context(), w.owner, &pluginv1.FindRequestRecordsRequest{By: &pluginv1.FindRequestRecordsRequest_Title{Title: movie("1")}})
	if want := []string{late.GetId(), stranger.GetId(), canceled.GetId()}; err != nil || !slices.Equal(ids(found), want) {
		t.Fatalf("found %v, %v; want %v, newest first", ids(found), err, want)
	}
	w.must(w.act(other, cancel, late), deleting(late))

	// The plugin does not matter, and neither does what became of a request.
	keys := []string{"movie:tmdb:1", "movie:tmdb:2", "movie:tmdb:3"}
	if asked, err := w.store.AskedFor(t.Context(), parent, keys); err != nil || !maps.Equal(asked, map[string]bool{keys[0]: true, keys[1]: true}) {
		t.Fatalf("the parent asked for %v, %v", asked, err)
	}

	list := func(filter requestsystem.ListFilter) []string {
		t.Helper()
		var out []string
		var after *requestsystem.Cursor
		for {
			page, next, err := w.store.ListRecords(t.Context(), w.owner, filter, after, 1)
			if err != nil {
				t.Fatal(err)
			}
			for _, record := range page {
				if len(record.GetData()) != 0 {
					t.Fatal("a list carries private data")
				}
			}
			out = append(out, ids(page)...)
			if next == nil {
				return out
			}
			after = next
			// A change to a record already returned must not move the rest.
			kid = w.must("", updating(with(w.get(kid.GetId()), waiting)))
		}
	}
	for name, tc := range map[string]struct {
		filter requestsystem.ListFilter
		want   []string
	}{
		"all":            {requestsystem.ListFilter{}, all},
		"account":        {requestsystem.ListFilter{AccountID: parent.AccountID}, []string{kid.GetId(), first.GetId(), canceled.GetId()}},
		"profile":        {requestsystem.ListFilter{AccountID: child.AccountID, ProfileID: child.ProfileID}, []string{kid.GetId()}},
		"needs approval": {requestsystem.ListFilter{Approval: pending, OpenOnly: true}, []string{first.GetId()}},
	} {
		if got := list(tc.filter); !slices.Equal(got, tc.want) {
			t.Errorf("%s = %v, want %v", name, got, tc.want)
		}
		if n, err := w.store.CountRecords(t.Context(), w.owner, tc.filter); err != nil || n != len(tc.want) {
			t.Errorf("%s: %d records, %v; want %d", name, n, err, len(tc.want))
		}
	}

	titles, err := w.store.TitleRecords(t.Context(), w.owner, []*pluginv1.RequestTitle{
		movie("3"), movie("404"), {MediaType: "series", ExternalIds: map[string]string{"tmdb": "1"}},
		{MediaType: "movie", ExternalIds: map[string]string{"tmdb": "1", "imdb": "tt1"}}, {MediaType: "movie"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var got [][]string
	for _, records := range titles {
		got = append(got, ids(records))
	}
	if want := [][]string{{kid.GetId()}, {}, {}, {stranger.GetId(), canceled.GetId()}, {}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("records by title = %v, want %v", got, want)
	}
}

// What a connected app made is told apart from the same person's own requests.
func TestRecordsRememberTheAppDB(t *testing.T) {
	w := newWorld(t)
	who := w.person(basic())
	made := map[string]string{}
	for i, app := range []string{"", "app-1", "app-2"} {
		record := about(request(waiting), movie(strconv.Itoa(i)))
		start, err := w.store.StartAction(t.Context(), w.owner, action(who, create, record, uuid.NewString()), requestsystem.Source{AppKeyID: app, PosterPath: "/" + app}, lease)
		if err != nil {
			t.Fatal(err)
		}
		made[app] = w.must(start.Token, creating(record)).GetId()
	}
	all := []string{made[""], made["app-1"], made["app-2"]}
	sources, err := w.store.Sources(t.Context(), w.owner, all)
	if err != nil {
		t.Fatal(err)
	}
	for app, id := range made {
		if want := (requestsystem.Source{AppKeyID: app, PosterPath: "/" + app}); !reflect.DeepEqual(sources[id], want) {
			t.Errorf("source of the request of %q = %+v, want %+v", app, sources[id], want)
		}
	}
	records, _, err := w.store.ListRecords(t.Context(), w.owner, requestsystem.ListFilter{AccountID: who.AccountID, AppKeyID: "app-2"}, nil, 10)
	if err != nil || !slices.Equal(ids(records), []string{made["app-2"]}) {
		t.Errorf("ListRecords = %v, %v", ids(records), err)
	}
}

type dueViewer struct {
	requestsystem.Plugin
	email string
}

func (v *dueViewer) Handle(_ context.Context, events []*pluginv1.RequestEvent) (*pluginv1.HandleRequestEventsResponse, error) {
	v.email = events[0].GetRequesterEmail()
	return &pluginv1.HandleRequestEventsResponse{HandledIds: []string{events[0].GetId()}}, nil
}

func TestDueRequesterEmailRequiresCurrentConsentDB(t *testing.T) {
	w := newWorld(t)
	who := w.person(basic())
	w.exec(`UPDATE users SET email='current@example.test' WHERE id=$1`, who.AccountID)
	w.exec(`UPDATE request_system_settings SET plugin_id=$1,capability_id=$2,share_requester_email=true`, w.owner.PluginID, w.owner.CapabilityID)
	t.Cleanup(func() {
		if _, err := w.pool.Exec(context.Background(), `UPDATE request_system_settings SET plugin_id=DEFAULT, capability_id=DEFAULT, share_requester_email=false WHERE plugin_id=$1`, w.owner.PluginID); err != nil {
			t.Error(err)
		}
	})
	deliver := func(title string, optedIn bool, want string) {
		t.Helper()
		r := about(request(working), movie(title))
		r.DueAt = past()
		w.new(who, r)
		v := new(dueViewer)
		n, err := w.store.DeliverDue(t.Context(), w.owner, v, optedIn, lease)
		if err != nil || n != 1 || v.email != want {
			t.Fatalf("delivered %d, correct requester email = %t, error %v", n, v.email == want, err)
		}
	}
	deliver("11", false, "")
	deliver("12", true, "current@example.test")
	w.exec(`UPDATE request_system_settings SET share_requester_email=false`)
	deliver("13", true, "")
}

// The host sets the origin independently of plugin updates. Deleting the
// final record must not turn a watchlist sync into a second submission.
func TestWatchlistHistorySurvivesPluginDeleteDB(t *testing.T) {
	w := newWorld(t)
	who := w.person(basic())
	other := w.profile(who.AccountID, basic())
	r := request(waiting)
	req := action(who, create, r, uuid.NewString())
	req.Origin = "watchlist"
	start, err := w.store.StartAction(t.Context(), w.owner, req, requestsystem.Source{}, lease)
	if err != nil {
		t.Fatal(err)
	}
	r = w.must(start.Token, creating(r))
	change := with(r, ended)
	change.Origin, change.Failed = "direct", true
	w.must("", updating(change))
	row := w.get(r.Id)
	if row.Origin != "watchlist" || !row.Failed {
		t.Errorf("origin=%q failed=%v", row.Origin, row.Failed)
	}
	w.must("", deleting(row))
	keys := requestsystem.TitleKeys(row.Title)
	for person, want := range map[requestsystem.Person]bool{who: true, other: false} {
		history, err := w.store.AskedFor(t.Context(), person, keys)
		if err != nil || history[keys[0]] != want {
			t.Errorf("history=%v, want title=%t, err=%v", history, want, err)
		}
	}
}
