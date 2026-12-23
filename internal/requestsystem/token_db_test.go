package requestsystem_test

import (
	"context"
	"reflect"
	"strconv"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/requests/conditions"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
	"github.com/Silo-Server/silo-server/internal/requestsystem/events"
)

// Only the call being answered says who is acting. Nothing a person or a
// plugin can choose or keep does.
func TestCommitTakesThePersonFromTheTokenAloneDB(t *testing.T) {
	w := newWorld(t)
	who := w.person(grants{"request": {Level: needsApproval}})
	approver := w.person(grants{"request.approve": {Level: allowed}})
	record := w.new(who, request(waiting))

	key := uuid.NewString()
	start, err := w.store.StartAction(t.Context(), w.owner, action(approver, approve, record, key), requestsystem.Source{}, lease)
	if err != nil {
		t.Fatal(err)
	}
	approves := updating(with(record, working))
	w.closed(requestsystem.ErrActionClosed, key, approves)
	w.refuse(unapproved, "", approves)

	// The token of one plugin's call is nothing to another plugin, not even
	// for a record it may write.
	mine := w.owner
	w.owner = requestsystem.Owner{PluginID: "test." + uuid.NewString(), CapabilityID: mine.CapabilityID}
	theirs := w.new(who, request(waiting))
	w.closed(requestsystem.ErrActionClosed, start.Token, updating(with(theirs, working)))
	w.owner = mine

	if n := w.count(`SELECT count(*) FROM request_system_actions a WHERE a::text LIKE '%' || $1 || '%'`, start.Token); n != 0 {
		t.Fatal("the token is stored in the clear")
	}
	if approved := w.must(start.Token, approves); approved.GetApproval() != granted {
		t.Fatalf("approval = %v, want granted", approved.GetApproval())
	}
	if _, err := w.store.FinishAction(t.Context(), w.owner, start.Token, finished("Approved.")); err != nil {
		t.Fatal(err)
	}
	w.closed(requestsystem.ErrActionClosed, start.Token, approves)
}

// A profile can send any number of actions, and Silo keeps the latest results
// for a repeated key. One still being answered is never dropped.
func TestActionsOfAProfileAreBoundedDB(t *testing.T) {
	w := newWorld(t)
	who, other := w.person(basic()), w.person(basic())
	asks := request(waiting)
	send := func(who requestsystem.Person, key string) requestsystem.ActionStart {
		t.Helper()
		start, err := w.store.StartAction(t.Context(), w.owner, action(who, create, asks, key), requestsystem.Source{}, lease)
		if err != nil {
			t.Fatal(err)
		}
		return start
	}
	refuse := func(who requestsystem.Person, key string) {
		t.Helper()
		if _, err := w.store.FinishAction(t.Context(), w.owner, send(who, key).Token, finished("No.")); err != nil {
			t.Fatal(err)
		}
	}
	refuse(other, "first")
	send(who, "slow")
	for i := range 110 {
		refuse(who, strconv.Itoa(i))
	}
	if n := w.count(`SELECT count(*) FROM request_system_actions WHERE user_id = $1`, who.AccountID); n != 102 {
		t.Errorf("%d actions are kept, want the 100 latest, the newest and the one being answered", n)
	}
	for _, tc := range []struct {
		who  requestsystem.Person
		key  string
		want requestsystem.ActionStatus
	}{{who, "109", requestsystem.ActionAnswered}, {who, "slow", requestsystem.ActionRunning}, {other, "first", requestsystem.ActionAnswered}, {who, "0", requestsystem.ActionRun}} {
		if got := send(tc.who, tc.key).Status; got != tc.want {
			t.Errorf("%q again: status %d, want %d", tc.key, got, tc.want)
		}
	}
}

// Retrying a request can replace it with a new one, for the person whose it is.
// Someone helping it along does not end up with a request of their own.
func TestRetryCreatesOnlyForItsRequesterDB(t *testing.T) {
	w := newWorld(t)
	who := w.person(basic())
	helper := w.person(grants{"request": {Level: allowed}, "request.approve": {Level: allowed}})
	record := w.new(who, request(ended))
	w.invalid(w.act(helper, retry, record), creating(request(waiting)))
	if again := w.must(w.act(who, retry, record), creating(request(waiting))); again.GetAccountId() != record.GetAccountId() {
		t.Fatalf("the new request is %v", again)
	}
}

// Asking again for a title keeps what Silo knew of it: a request without its
// rating is hidden from everyone with a rating limit, and one without its facts
// could follow other rules.
func TestAskingAgainKeepsWhatIsKnownDB(t *testing.T) {
	w := newWorld(t)
	who, album := w.person(basic()), request(waiting)
	album.Title = &pluginv1.RequestTitle{MediaType: "music", ExternalIds: map[string]string{"house": "a"}, Name: "Album"}
	told := requestsystem.Source{ImageURL: "https://covers.example.test/1", ContentRating: "PG",
		Facts: &conditions.Facts{Year: 1984, GenreIDs: []int{16}, ContentRating: new("PG")}}
	start, err := w.store.StartAction(t.Context(), w.owner, action(who, create, album, uuid.NewString()), told, lease)
	if err != nil {
		t.Fatal(err)
	}
	first := w.must(start.Token, creating(album))
	again := w.must(w.act(who, retry, first), creating(album))
	kept, err := w.store.Sources(t.Context(), w.owner, []string{again.GetId()})
	if err != nil || !reflect.DeepEqual(kept[again.GetId()], told) || again.GetId() == first.GetId() {
		t.Fatalf("the new request has %+v, %v; want %+v", kept[again.GetId()], err, told)
	}
}

// Withdrawing a request keeps its slot, or requesting and withdrawing could
// repeat without limit. Anything else that ends one gives the slot back.
func TestWithdrawingKeepsTheSlotDB(t *testing.T) {
	w := newWorld(t)
	other := w.person(grants{"request": {Level: allowed}, "request.approve": {Level: allowed}})
	for name, tc := range map[string]struct {
		end  func(who requestsystem.Person, record *pluginv1.RequestRecord)
		kept bool
	}{
		"withdrawn": {func(who requestsystem.Person, record *pluginv1.RequestRecord) {
			w.must(w.act(who, cancel, record), updating(with(record, ended)))
		}, true},
		"withdrawn, ended later": {func(who requestsystem.Person, record *pluginv1.RequestRecord) {
			record = w.must(w.act(who, cancel, record), updating(with(record, attention)))
			w.must("", updating(with(record, ended)))
		}, true},
		"withdrawn and deleted": {func(who requestsystem.Person, record *pluginv1.RequestRecord) {
			w.must(w.act(who, cancel, record), deleting(record))
		}, true},
		"taken off the watchlist": {func(who requestsystem.Person, record *pluginv1.RequestRecord) {
			if err := events.WatchlistRemoved(t.Context(), w.pool, who, "movie", record.GetTitle().GetExternalIds()); err != nil {
				t.Fatal(err)
			}
			w.must("", updating(with(record, ended)))
		}, true},
		"taken off the watchlist before it was requested": {func(who requestsystem.Person, record *pluginv1.RequestRecord) {
			if err := events.WatchlistRemoved(t.Context(), w.pool, who, "movie", record.GetTitle().GetExternalIds()); err != nil {
				t.Fatal(err)
			}
			w.exec(`UPDATE request_system_events SET created_at = created_at - interval '1 minute' WHERE user_id = $1`, who.AccountID)
			w.must("", updating(with(record, ended)))
		}, false},
		"declined": {func(_ requestsystem.Person, record *pluginv1.RequestRecord) {
			w.must(w.act(other, decline, record), updating(with(record, ended)))
		}, false},
		"canceled by someone else": {func(_ requestsystem.Person, record *pluginv1.RequestRecord) {
			w.must(w.act(other, cancel, record), updating(with(record, ended)))
		}, false},
		"failed": {func(_ requestsystem.Person, record *pluginv1.RequestRecord) {
			w.must("", updating(with(record, ended)))
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			who := w.person(grants{"request": {Level: allowed, AccountLimit: &requestsystem.Limit{Requests: 1, Days: 7}}})
			tc.end(who, w.new(who, request(waiting)))
			next := about(request(waiting), movie("2"))
			response, err := w.commit(w.act(who, create, next), creating(next))
			if err != nil {
				t.Fatal(err)
			}
			limit, made := response.GetProblem().GetCode() == limited, response.GetProblem() == nil && len(response.GetRecords()) == 1
			if limit != tc.kept || made == tc.kept {
				t.Fatalf("next request = %v, want the slot kept %v", response, tc.kept)
			}
		})
	}
}

// A title can arrive while its request waits for approval. Then there is
// nothing left to approve, and still nothing the plugin may order.
func TestTitleArrivesBeforeApprovalDB(t *testing.T) {
	w := newWorld(t)
	has := false
	w.store.UseLibrary(func(context.Context, pgx.Tx, *pluginv1.RequestTitle, []int32) (bool, error) { return has, nil })
	who := w.person(grants{"request": {Level: needsApproval}, uhd: {Level: allowed}})
	record, better := w.new(who, request(waiting)), w.new(who, about(request(waiting, uhd), movie("2")))
	w.refuse(unapproved, "", updating(with(record, done)))
	has = true
	w.refuse(unapproved, "", updating(with(record, working)))
	w.refuse(unapproved, "", updating(with(better, done))) // it may be the 1080p copy
	record = w.must("", updating(with(record, done)))
	if record.GetApproval() != pluginv1.RequestApproval_REQUEST_APPROVAL_NOT_NEEDED {
		t.Fatalf("approval = %v, want not needed", record.GetApproval())
	}
	w.invalid("", updating(with(record, working)))

	// Whether they may still ask for it says nothing about what is there.
	blocked := w.person(basic())
	record = w.new(blocked, request(waiting))
	w.perms.set(blocked, grants{})
	w.refuse(permission, "", updating(with(record, working)))
	w.must("", updating(with(record, done)))
}
