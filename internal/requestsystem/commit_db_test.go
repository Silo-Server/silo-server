package requestsystem_test

import (
	"context"
	"math/rand/v2"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/requestsystem"
)

type codes = []pluginv1.RequestCommitProblemCode

// Two servers, two profiles of one account, one slot left: one gets it.
func TestLimitRaceDB(t *testing.T) {
	w := newWorld(t)
	held := grants{"request": {Level: allowed, AccountLimit: &requestsystem.Limit{Requests: 2, Days: 7}}}
	parent := w.person(held)
	child := w.profile(parent.AccountID, held)
	w.new(parent, about(request(waiting), movie("10")))

	got, together := w.race(w.create(parent, about(request(waiting), movie("11"))), w.create(child, about(request(waiting), movie("12"))))
	if want := (codes{committed, limited}); together || !reflect.DeepEqual(got, want) {
		t.Fatalf("two servers counted at once: %v, or took the last slot: %v", together, got)
	}
}

// Two people on two servers ask for one title: one open record, and the other
// is told which.
func TestTitleRaceDB(t *testing.T) {
	w := newWorld(t)
	one, two := w.person(basic()), w.person(basic())
	record := unique(request(waiting), "movie:1")

	got, _ := w.race(w.create(one, record), w.create(two, record))
	if want := (codes{committed, duplicate}); !reflect.DeepEqual(got, want) {
		t.Fatalf("one title requested twice: %v", got)
	}
	open, _, err := w.store.FindRecords(t.Context(), w.owner, &pluginv1.FindRequestRecordsRequest{
		By: &pluginv1.FindRequestRecordsRequest_UniqueKey{UniqueKey: "movie:1"}, OpenOnly: true,
	})
	if err != nil || len(open) != 1 {
		t.Fatalf("open records for the key = %v, %v; want one", ids(open), err)
	}
	if problem := w.refuse(duplicate, w.act(two, create, record), creating(record)); problem.GetRecordId() != open[0].GetId() {
		t.Fatalf("duplicate names %q, want the open record %q", problem.GetRecordId(), open[0].GetId())
	}

	// A season and the whole series have different keys. Only the plugin
	// knows they overlap, so it must see the first order when deciding the
	// second, even on another node with just one of the same title IDs.
	for _, tc := range []struct {
		name          string
		first, second pluginv1.RequestActionKind
	}{
		{"create-create", create, create},
		{"retry-create", retry, create},
		{"create-retry", create, retry},
		{"retry-retry", retry, retry},
	} {
		t.Run(tc.name, func(t *testing.T) { checkTitleOrder(t, tc.first, tc.second) })
	}
}

func checkTitleOrder(t *testing.T, first, second pluginv1.RequestActionKind) {
	w := newWorld(t)
	one, two := w.person(basic()), w.person(basic())
	series := &pluginv1.RequestTitle{MediaType: "series", ExternalIds: map[string]string{"tmdb": "11", "tvdb": "12"}, Name: "Series"}
	whole := unique(about(request(waiting), series), "whole")
	write := creating(whole)
	if first == retry {
		whole = w.new(one, with(whole, ended))
		write = updating(with(whole, waiting))
	}
	part := unique(about(request(waiting), &pluginv1.RequestTitle{MediaType: "series", ExternalIds: map[string]string{"tvdb": "12"}, Name: "Series"}), "season")
	part.Seasons = []int32{1}
	if second == retry {
		part = w.new(two, with(part, ended))
	}
	season := action(two, second, part, "second")
	if second == create {
		season.Seasons = part.Seasons
	}
	token := w.act(one, first, whole)
	held := w.hold()
	var both sync.WaitGroup
	both.Go(func() {
		if response, err := w.commit(token, write); err != nil || response.GetProblem() != nil {
			t.Errorf("whole series: %v, %v", response, err)
		}
	})
	w.reached(held, "")

	_, other := w.server()
	checked := &pause{entered: make(chan struct{})}
	plugin := titleCheck{read: func(ctx context.Context) {
		records, _, err := other.FindRecords(ctx, w.owner, &pluginv1.FindRequestRecordsRequest{By: &pluginv1.FindRequestRecordsRequest_Title{Title: part.GetTitle()}, OpenOnly: true})
		close(checked.entered)
		if err != nil || len(records) != 1 || len(records[0].GetSeasons()) != 0 {
			t.Errorf("season request found %d open records, want the whole series: %v", len(records), err)
		}
	}}
	both.Go(func() {
		if _, err := other.Act(t.Context(), w.owner, plugin, season, requestsystem.Source{}); err != nil {
			t.Errorf("season: %v", err)
		}
	})
	w.reached(checked, "%request_system_actions%")
	close(held.resume)
	both.Wait()
}

type titleCheck struct {
	requestsystem.Plugin
	read func(context.Context)
}

func (p titleCheck) Act(ctx context.Context, _ *pluginv1.RequestActionRequest) (*pluginv1.RequestActionResponse, error) {
	p.read(ctx)
	return refusal(), nil
}

// Done, ended and removed release the keys; attention does not. A batch is
// judged by how it leaves the records.
func TestUniqueKeysFollowOpenRecordsDB(t *testing.T) {
	w := newWorld(t)
	who := w.person(basic())
	for _, tc := range []struct {
		path  []pluginv1.RequestPhase
		frees bool
	}{
		{[]pluginv1.RequestPhase{working, done}, true},
		{[]pluginv1.RequestPhase{ended}, true},
		{[]pluginv1.RequestPhase{working, done, removed}, true},
		{[]pluginv1.RequestPhase{working, attention}, false},
	} {
		key := "movie:" + tc.path[len(tc.path)-1].String()
		first := w.new(who, unique(request(waiting), key))
		for _, phase := range tc.path {
			first = w.must("", updating(with(first, phase)))
		}
		next := unique(request(waiting), key)
		if !tc.frees {
			w.refuse(duplicate, w.act(who, create, next), creating(next))
			continue
		}
		second := w.new(who, next)
		if first.GetPhase() != ended {
			continue
		}
		// The key has moved on: the ended record cannot open again on it,
		// and nothing of the refused commit stays.
		problem := w.refuse(duplicate, w.act(who, retry, first), updating(with(first, waiting)))
		if problem.GetRecordId() != second.GetId() || w.get(first.GetId()).GetPhase() != ended {
			t.Fatalf("reopening on a taken key: %v, record now %v", problem, w.get(first.GetId()))
		}
		// Taking the key over in one batch works in either order.
		replacement := unique(request(waiting), key)
		if response, err := w.commit(w.act(who, create, replacement), creating(replacement), updating(with(second, ended))); err != nil || response.GetProblem() != nil {
			t.Fatalf("handing a key over in one commit = %v, %v", response, err)
		}
	}
}

func TestStaleRevisionDB(t *testing.T) {
	w := newWorld(t)
	who := w.person(basic())
	first := w.new(who, request(waiting))
	other := w.new(who, about(request(waiting), movie("2")))

	advance := func(store *requestsystem.Store) pluginv1.RequestCommitProblemCode {
		response, err := store.Commit(t.Context(), w.owner, &pluginv1.CommitRequestRecordsRequest{
			Writes: []*pluginv1.RequestRecordWrite{updating(with(first, working))},
		})
		if err != nil {
			t.Errorf("commit: %v", err)
		}
		return response.GetProblem().GetCode()
	}
	if got, _ := w.race(advance, advance); !reflect.DeepEqual(got, codes{committed, stale}) {
		t.Fatalf("two updates of one revision: %v", got)
	}
	// One stale write takes the good one before it down with it.
	problem := w.refuse(stale, "", updating(with(other, working)), deleting(first))
	if problem.GetWriteIndex() != 1 || problem.GetRecordId() != first.GetId() {
		t.Fatalf("stale problem = %v, want write 1 and its record", problem)
	}
	if now := w.get(other.GetId()); now.GetPhase() != waiting || now.GetRevision() != other.GetRevision() {
		t.Fatalf("a refused commit wrote %v", now)
	}
	if now := w.get(first.GetId()); now == nil || now.GetRevision() != 2 {
		t.Fatalf("the record after one of two updates = %v, want revision 2", now)
	}
}

// A request that needs approval starts pending, and nothing but an approve
// action on it, by someone who may approve, gets it going.
func TestApprovalCannotBeBypassedDB(t *testing.T) {
	w := newWorld(t)
	who := w.person(grants{"request": {Level: allowed}, uhd: {Level: needsApproval}})
	approver := w.person(grants{"request.approve": {Level: allowed}})
	delivered := []pluginv1.RequestPhase{working, done, removed}

	// Created already under way.
	for _, phase := range delivered {
		record := request(phase, uhd)
		w.refuse(unapproved, w.act(who, create, record), creating(record))
	}

	createKey := w.act(who, create, request(waiting))
	record := w.must(createKey, creating(request(waiting, uhd)))
	if record.GetApproval() != pending {
		t.Fatalf("approval of a new record = %v, want pending", record.GetApproval())
	}
	// From an event, whatever the plugin claims.
	for _, phase := range delivered {
		forged := with(record, phase)
		forged.Approval = granted
		w.refuse(unapproved, "", updating(forged))
	}
	// A second commit for the action that created it.
	w.closed(requestsystem.ErrActionCommitted, createKey, updating(with(record, working)))
	// Without the permission that needs approval, or by way of another phase.
	record = w.must("", updating(with(record, waiting, "request")))
	record = w.must("", updating(with(record, attention)))
	w.refuse(unapproved, "", updating(with(record, working)))
	record = w.must("", updating(with(record, waiting, uhd)))
	record = w.must("", updating(with(record, ended)))
	w.invalid("", updating(with(record, waiting)))
	w.refuse(unapproved, w.act(who, retry, record), updating(with(record, working)))
	record = w.must(w.act(who, retry, record), updating(with(record, waiting)))
	if record.GetApproval() != pending {
		t.Fatalf("approval after a detour = %v, want still pending", record.GetApproval())
	}

	// An approve action by someone who may not.
	if problem := w.refuse(permission, w.act(who, approve, record), updating(with(record, working))); problem.GetPermission() != "request.approve" {
		t.Fatalf("problem = %v, want request.approve", problem)
	}
	// An approve action on another record, or after its answer or its time.
	other := w.new(who, about(request(waiting, uhd), movie("2")))
	w.refuse(unapproved, w.act(approver, approve, other), updating(with(other, working)), updating(with(record, working)))
	answered := w.act(approver, approve, record)
	if _, err := w.store.FinishAction(t.Context(), w.owner, answered, refusal()); err != nil {
		t.Fatal(err)
	}
	w.closed(requestsystem.ErrActionClosed, answered, updating(with(record, working)))
	late := w.act(approver, approve, record)
	w.exec(`UPDATE request_system_actions SET lease_until = now() WHERE plugin_id = $1 AND token_hash IS NOT NULL`, w.owner.PluginID)
	w.closed(requestsystem.ErrActionClosed, late, updating(with(record, working)))
	w.closed(requestsystem.ErrActionClosed, "never-started", updating(with(record, working)))

	w.refuse(unapproved, "", updating(with(record, working)))
	record = w.must(w.act(approver, approve, record), updating(with(record, working)))
	if record.GetApproval() != granted {
		t.Fatalf("approval after an approve action = %v, want granted", record.GetApproval())
	}
}

// An approval covers what the approver was looking at.
func TestApprovalCoversWhatWasSeenDB(t *testing.T) {
	w := newWorld(t)
	who := w.person(grants{"request": {Level: needsApproval}, uhd: {Level: needsApproval}})
	approver := w.person(grants{"request.approve": {Level: allowed}})
	record := w.new(who, request(waiting))

	// The plugin adds 4K while the approver looks at the older version.
	seen := w.act(approver, approve, record)
	upgraded := w.must("", updating(with(record, waiting, uhd)))
	w.refuse(stale, seen, updating(with(upgraded, working)))
	// A change of wording is not a reason to look again.
	seen = w.act(approver, approve, upgraded)
	relabelled := w.must("", updating(with(upgraded, waiting)))
	record = w.must(seen, updating(with(relabelled, waiting)))
	if record.GetApproval() != granted {
		t.Fatalf("approval = %v, want granted", record.GetApproval())
	}
	w.must("", updating(with(record, working)))

	// 4K added by the approve commit itself, or to an approved record.
	plain := w.new(who, about(request(waiting), movie("2")))
	w.refuse(unapproved, w.act(approver, approve, plain), updating(with(plain, working, uhd)))
	plain = w.must(w.act(approver, approve, plain), updating(with(plain, working)))
	w.refuse(unapproved, "", updating(with(plain, working, uhd)))
	if plain = w.must("", updating(with(plain, waiting, uhd))); plain.GetApproval() != pending {
		t.Fatalf("approval after adding 4K = %v, want pending again", plain.GetApproval())
	}
	// An approval given before the request was canceled does not revive it.
	early := w.act(approver, approve, plain)
	plain = w.must("", updating(with(plain, ended)))
	w.refuse(stale, early, updating(with(plain, working)))
}

// Only someone who may approve declines, and only an approval undoes it.
func TestDeclineStandsDB(t *testing.T) {
	w := newWorld(t)
	who := w.person(grants{"request": {Level: needsApproval}})
	approver := w.person(grants{"request.approve": {Level: allowed}})
	record := w.new(who, request(waiting))

	w.refuse(permission, w.act(who, decline, record), updating(with(record, ended)))
	// Turning a request down is not a way to make one, for the approver.
	w.perms.set(approver, grants{"request.approve": {Level: allowed}, "request": {Level: allowed}})
	for _, kind := range []pluginv1.RequestActionKind{approve, decline, cancel} {
		w.invalid(w.act(approver, kind, record), creating(request(working)))
	}
	record = w.must(w.act(approver, decline, record), updating(with(record, ended)))
	if record.GetApproval() != declined {
		t.Fatalf("approval after a decline = %v", record.GetApproval())
	}
	for _, phase := range []pluginv1.RequestPhase{waiting, working} {
		w.refuse(unapproved, w.act(who, retry, record), updating(with(record, phase)))
	}
	record = w.must(w.act(approver, approve, record), updating(with(record, working)))
	if record.GetApproval() != granted {
		t.Fatalf("approval after a change of mind = %v", record.GetApproval())
	}
}

// Access counts when the request starts, not only when it was made.
func TestPermissionLostWhileWaitingDB(t *testing.T) {
	w := newWorld(t)
	both := grants{"request": {Level: allowed}, uhd: {Level: allowed}}
	who := w.person(both)
	record := w.new(who, request(waiting, uhd))

	w.perms.set(who, basic())
	for _, phase := range []pluginv1.RequestPhase{working, done} {
		if problem := w.refuse(permission, "", updating(with(record, phase))); problem.GetPermission() != uhd {
			t.Fatalf("problem = %v, want the lost permission", problem)
		}
	}
	// The plugin can still say why, and passing through attention is not a
	// way around the check.
	record = w.must("", updating(with(record, attention)))
	w.refuse(permission, "", updating(with(record, working)))

	// Kept, but in need of approval by now: it reaches the approver's list.
	w.perms.set(who, grants{"request": {Level: allowed}, uhd: {Level: needsApproval}})
	w.refuse(unapproved, "", updating(with(record, working)))
	if record = w.must("", updating(with(record, waiting))); record.GetApproval() != pending {
		t.Fatalf("approval = %v, want pending", record.GetApproval())
	}
	// Approving gives nothing the requester has lost, also when the plugin
	// starts the work later.
	approver := w.person(grants{"request.approve": {Level: allowed}})
	w.perms.set(who, basic())
	if problem := w.refuse(permission, w.act(approver, approve, record), updating(with(record, waiting))); problem.GetPermission() != uhd {
		t.Fatalf("approving: problem = %v, want the lost permission", problem)
	}

	// A request under way is not stopped halfway.
	w.perms.set(who, both)
	running := w.new(who, about(request(working, uhd), movie("2")))
	w.perms.set(who, grants{})
	running = w.must("", updating(with(running, attention)))
	running = w.must("", updating(with(running, working)))

	// Something added to it that waits for approval is checked like a start.
	w.perms.set(who, grants{"request": {Level: allowed}, "extra": {Level: needsApproval}})
	running = w.must("", updating(with(running, attention, "extra", uhd)))
	w.perms.set(who, basic())
	w.refuse(permission, w.act(approver, approve, running), updating(with(running, attention)))

	// Opening an ended request again is asking for it again.
	running = w.must("", updating(with(running, ended)))
	w.refuse(permission, w.act(who, retry, running), updating(with(running, waiting)))
}

// The requester is whoever the action was verified for, and the basic
// permission applies whether or not the plugin names it.
func TestCreateBelongsToTheViewerDB(t *testing.T) {
	w := newWorld(t)
	who, stranger := w.person(grants{"request": {Level: needsApproval}}), w.person(basic())

	named := request(waiting)
	named.AccountId, named.ProfileId, named.Approval = strconv.Itoa(stranger.AccountID), stranger.ProfileID, granted
	record := w.new(who, named)
	if record.GetAccountId() != strconv.Itoa(who.AccountID) || record.GetProfileId() != who.ProfileID || record.GetApproval() != pending {
		t.Fatalf("record = %v, want it to be the viewer's and pending", record)
	}
	w.invalid("", creating(request(waiting)))
	// Another title was never checked against the viewer's rating limit.
	w.invalid(w.act(who, create, request(waiting)), creating(about(request(waiting), movie("2"))))

	w.perms.set(who, grants{})
	if problem := w.refuse(permission, w.act(who, create, request(waiting)), creating(request(waiting))); problem.GetPermission() != "request" {
		t.Fatalf("problem = %v, want request", problem)
	}
}

// What gives a slot back is a request that ended before it was delivered,
// and nothing else.
func TestLimitSlotsDB(t *testing.T) {
	w := newWorld(t)
	held := grants{"request": {Level: allowed, AccountLimit: &requestsystem.Limit{Requests: 1, Days: 7}}}
	next := request(waiting)
	full := func(who requestsystem.Person) {
		t.Helper()
		w.refuse(limited, w.act(who, create, next), creating(next))
	}

	who := w.person(held)
	first := w.new(who, request(waiting))
	full(who)
	first = w.must("", updating(with(first, ended)))
	second := w.new(who, next)
	// Opening the ended one again needs a slot like any other.
	w.refuse(limited, w.act(who, retry, first), updating(with(first, waiting)))
	second = w.must("", updating(with(second, working)))
	second = w.must("", updating(with(second, done)))
	full(who)
	if response, err := w.commit("", deleting(second)); err != nil || response.GetProblem() != nil {
		t.Fatalf("delete = %v, %v", response, err)
	}
	full(who)

	// Nor does deleting the profile that asked.
	parent := w.person(held)
	child := w.profile(parent.AccountID, held)
	w.new(child, request(waiting))
	w.exec(`DELETE FROM user_profiles WHERE user_id = $1 AND id = $2`, child.AccountID, child.ProfileID)
	full(parent)

	// A profile's own limit leaves the rest of the account alone, and a slot
	// is free again once the window has passed.
	parent = w.person(basic())
	child = w.profile(parent.AccountID, grants{"request": {Level: allowed, ProfileLimit: &requestsystem.Limit{Requests: 1, Days: 7}}})
	w.new(parent, request(waiting))
	w.new(child, request(waiting))
	full(child)
	w.new(parent, request(waiting))
	w.exec(`UPDATE request_system_usage SET used_at = now() - interval '8 days' WHERE user_id = $1`, child.AccountID)
	w.new(child, request(waiting))

	// 4K added later takes a 4K slot.
	who = w.person(grants{"request": {Level: allowed}, uhd: {Level: allowed, AccountLimit: &requestsystem.Limit{Requests: 1, Days: 7}}})
	w.new(who, request(waiting, uhd))
	plain := w.new(who, request(waiting))
	if problem := w.refuse(limited, "", updating(with(plain, waiting, uhd))); problem.GetPermission() != uhd {
		t.Fatalf("problem = %v, want 4K", problem)
	}
}

// Nothing is requested again without a person.
func TestDeliveredAndEndedStayOverDB(t *testing.T) {
	w := newWorld(t)
	who := w.person(basic())
	record := w.new(who, request(working))
	record = w.must("", updating(with(record, done)))
	record = w.must("", updating(with(record, removed)))
	for _, phase := range []pluginv1.RequestPhase{waiting, working, attention, ended} {
		w.invalid(w.act(who, retry, record), updating(with(record, phase)))
	}
	// Someone put the file back.
	w.must("", updating(with(record, done)))

	over := w.must("", updating(with(w.new(who, about(request(waiting), movie("2"))), ended)))
	for _, key := range []string{"", w.act(who, cancel, over), w.act(who, create, request(waiting)), w.act(who, retry, record)} {
		w.invalid(key, updating(with(over, working)))
	}
	w.must(w.act(who, retry, over), updating(with(over, working)))
}

// A deletion and a commit for the same person wait for each other. The commit
// here goes on to write a row that refers to the person, which deadlocks if
// the deletion could take the person's row first.
func TestCommitAndDeletionTakeTurnsDB(t *testing.T) {
	w := newWorld(t)
	held := grants{"request": {Level: allowed}, uhd: {Level: allowed}}
	for _, query := range []string{
		`DELETE FROM users WHERE id = $1 AND $2::text <> ''`, `DELETE FROM user_profiles WHERE user_id = $1 AND id = $2`,
	} {
		who := w.person(held)
		record := w.new(who, request(waiting))
		var both sync.WaitGroup
		commit := w.hold()
		both.Go(func() { w.must("", updating(with(record, waiting, uhd))) })
		w.reached(commit, "")
		both.Go(func() { w.exec(query, who.AccountID, who.ProfileID) })
		w.reached(&pause{}, "DELETE FROM user%")
		close(commit.resume)
		both.Wait()
		if w.get(record.GetId()) != nil {
			t.Fatal("the record outlived its person")
		}

		// The deletion is first: the commit finds nobody to write for.
		who = w.person(held)
		key := w.act(who, create, request(waiting))
		tx, err := w.pool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(t.Context(), query, who.AccountID, who.ProfileID); err != nil {
			t.Fatal(err)
		}
		both.Go(func() { w.closed(requestsystem.ErrActionClosed, key, creating(request(waiting))) })
		w.reached(&pause{}, "%FOR KEY SHARE%")
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
		both.Wait()
	}
}

// Commits over several accounts and keys, deletions of the accounts and
// profiles they touch, and claims, all at once. A deadlock would surface here
// as an error. It runs for about two seconds to give one a chance.
func TestConcurrentWritersDoNotDeadlockDB(t *testing.T) {
	w := newWorld(t)
	people := make([]requestsystem.Person, 6)
	for i := range people {
		people[i] = w.person(basic())
	}
	stop := time.Now().Add(2 * time.Second)
	var all sync.WaitGroup
	for worker := range 8 {
		_, store := w.server()
		all.Go(func() {
			for n := 0; time.Now().Before(stop) && t.Context().Err() == nil; n++ {
				records, _, err := store.ListRecords(t.Context(), w.owner, requestsystem.ListFilter{}, nil, 40)
				if err != nil {
					t.Errorf("list: %v", err)
					return
				}
				rand.Shuffle(len(records), func(i, j int) { records[i], records[j] = records[j], records[i] })
				var writes []*pluginv1.RequestRecordWrite
				for _, record := range records[:min(len(records), 6)] {
					phase := []pluginv1.RequestPhase{working, attention, ended}[rand.IntN(3)]
					if record.GetPhase() == ended {
						writes = append(writes, deleting(record))
						continue
					}
					writes = append(writes, updating(unique(with(record, phase), "k"+strconv.Itoa(rand.IntN(12)), "k"+strconv.Itoa(rand.IntN(12)))))
				}
				who := people[rand.IntN(len(people))]
				next := unique(request(waiting), "k"+strconv.Itoa(rand.IntN(12)))
				key := who.ProfileID + "-" + strconv.Itoa(worker) + "-" + strconv.Itoa(n)
				start, err := store.StartAction(t.Context(), w.owner, action(who, create, next, key), requestsystem.Source{}, lease)
				if err != nil {
					t.Errorf("start: %v", err)
					return
				}
				if _, err := store.Commit(t.Context(), w.owner, &pluginv1.CommitRequestRecordsRequest{ActToken: start.Token, Writes: []*pluginv1.RequestRecordWrite{creating(next)}}); err != nil {
					t.Errorf("create: %v", err)
				}
				if len(writes) > 0 {
					if _, err := store.Commit(t.Context(), w.owner, &pluginv1.CommitRequestRecordsRequest{Writes: writes}); err != nil {
						t.Errorf("commit: %v", err)
					}
				}
				due, err := store.ClaimDue(t.Context(), w.owner, 10, lease)
				if err == nil {
					err = store.FinishDue(t.Context(), w.owner, due)
				}
				if err != nil {
					t.Errorf("claim: %v", err)
				}
			}
		})
	}
	// People come and go: a throwaway account asks for something and is
	// deleted, profile first or all at once, while the others write.
	all.Go(func() {
		for time.Now().Before(stop) && t.Context().Err() == nil {
			gone := w.person(basic())
			record := request(waiting)
			due := w.act(gone, create, record)
			record.DueAt = past()
			w.must(due, creating(record))
			if rand.IntN(2) == 0 {
				w.exec(`DELETE FROM user_profiles WHERE user_id = $1 AND id = $2`, gone.AccountID, gone.ProfileID)
			}
			w.exec(`DELETE FROM users WHERE id = $1`, gone.AccountID)
		}
	})
	all.Wait()
	if left := w.count(`SELECT count(*) FROM request_system_keys k JOIN request_system_records r ON r.id = k.record_id
		WHERE k.plugin_id = $1 AND NOT (k.unique_key = ANY(r.unique_keys) AND r.phase IN ('waiting', 'working', 'attention'))`, w.owner.PluginID); left != 0 {
		t.Fatalf("%d keys are held by records that do not hold them", left)
	}
}
