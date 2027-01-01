package events_test

import (
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
	"github.com/Silo-Server/silo-server/internal/requestsystem/events"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

const timeout = 10 * time.Second

// plugin answers Handle with a function and remembers what it was handed.
type plugin struct {
	requestsystem.Plugin
	mu     sync.Mutex
	handed []*pluginv1.RequestEvent
	handle func([]*pluginv1.RequestEvent) ([]string, error)
}

func (p *plugin) Handle(_ context.Context, batch []*pluginv1.RequestEvent) (*pluginv1.HandleRequestEventsResponse, error) {
	p.mu.Lock()
	p.handed = append(p.handed, batch...)
	p.mu.Unlock()
	handled, err := p.handle(batch)
	return &pluginv1.HandleRequestEventsResponse{HandledIds: handled}, err
}

func ids(batch []*pluginv1.RequestEvent) []string {
	out := make([]string, len(batch))
	for i, event := range batch {
		out[i] = event.GetId()
	}
	return out
}

func acknowledge(batch []*pluginv1.RequestEvent) ([]string, error) { return ids(batch), nil }

type world struct {
	t      *testing.T
	pool   *pgxpool.Pool
	owner  requestsystem.Owner
	plugin *plugin
}

func newWorld(t *testing.T) *world {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	w := &world{t: t, owner: requestsystem.Owner{PluginID: "test." + uuid.NewString(), CapabilityID: "requests"}, plugin: &plugin{handle: acknowledge}}
	var err error
	if w.pool, err = pgxpool.New(t.Context(), dsn); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.pool.Close)
	t.Cleanup(func() {
		w.exec(`DELETE FROM request_system_events WHERE plugin_id = $1`, w.owner.PluginID)
		w.exec(`DELETE FROM request_system_turns WHERE plugin_id = $1`, w.owner.PluginID)
	})
	return w
}

func (w *world) exec(query string, args ...any) {
	w.t.Helper()
	if _, err := w.pool.Exec(context.WithoutCancel(w.t.Context()), query, args...); err != nil {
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

func (w *world) waiting() int {
	w.t.Helper()
	return w.count(`SELECT count(*) FROM request_system_events WHERE plugin_id = $1`, w.owner.PluginID)
}

func (w *world) person() requestsystem.Person {
	w.t.Helper()
	name := "events-" + uuid.NewString()
	account := w.count(`INSERT INTO users (username, email, password_hash, role) VALUES ($1, $2, 'x', 'user') RETURNING id`, name, name+"@example.test")
	w.t.Cleanup(func() { w.exec(`DELETE FROM users WHERE id = $1`, account) })
	return w.profile(account)
}

func (w *world) profile(account int) requestsystem.Person {
	w.t.Helper()
	person := requestsystem.Person{AccountID: account, ProfileID: uuid.NewString()}
	w.exec(`INSERT INTO user_profiles (user_id, id, name) VALUES ($1, $2, $2)`, account, person.ProfileID)
	return person
}

func (w *world) request(who requestsystem.Person, tmdb, phase string) {
	w.t.Helper()
	w.exec(`INSERT INTO request_system_records (id, plugin_id, capability_id, user_id, profile_id, media_type, external_ids, title_keys,
			name, year, seasons, permissions, approval, approved_permissions, phase, label, detail, reason, content, unique_keys, data)
		VALUES ($1, $2, $3, $4, $5, 'movie', $6, $7, $8, 2026, '{}', '{request}', 'not_needed', '{}', $9, '', '', '', '{}', '{}', '')`,
		uuid.NewString(), w.owner.PluginID, w.owner.CapabilityID, who.AccountID, who.ProfileID,
		map[string]string{"tmdb": tmdb}, []string{"movie:tmdb:" + tmdb}, "Movie "+tmdb, phase)
}

// changed records that these movies changed in the library.
func (w *world) changed(tmdb ...string) {
	w.t.Helper()
	titles := make([]*pluginv1.RequestTitle, len(tmdb))
	for i, id := range tmdb {
		titles[i] = &pluginv1.RequestTitle{MediaType: "movie", ExternalIds: map[string]string{"tmdb": id}}
	}
	if err := pgx.BeginFunc(w.t.Context(), w.pool, func(tx pgx.Tx) error {
		return events.LibraryChanged(w.t.Context(), tx, w.owner, tmdb, titles)
	}); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) open(context.Context) (requestsystem.Plugin, error) { return w.plugin, nil }

func (w *world) deliver() (int, error) {
	w.t.Helper()
	return events.NewOutbox(w.pool).Deliver(w.t.Context(), w.owner, w.open, timeout)
}

// must delivers and expects this many acknowledged events.
func (w *world) must(want int) {
	w.t.Helper()
	if n, err := w.deliver(); n != want || err != nil {
		w.t.Fatalf("Deliver = %d, %v; want %d", n, err, want)
	}
}

func title(event *pluginv1.RequestEvent) string {
	return event.GetLibraryChanged().GetExternalIds()["tmdb"]
}

func TestDeliverUntilAcknowledgedDB(t *testing.T) {
	w := newWorld(t)
	w.changed("1", "2", "3")
	// The plugin deals with one, and while it does title 2 changes again.
	w.plugin.handle = func(batch []*pluginv1.RequestEvent) ([]string, error) {
		w.changed("2")
		at := slices.IndexFunc(batch, func(event *pluginv1.RequestEvent) bool { return title(event) == "2" })
		w.plugin.handle = func([]*pluginv1.RequestEvent) ([]string, error) { return nil, nil }
		return []string{batch[at].GetId()}, nil
	}
	w.must(1)
	seen := map[string][]string{}
	for _, event := range w.plugin.handed {
		seen[title(event)] = append(seen[title(event)], event.GetId())
	}
	if len(seen["1"]) != 1 || len(seen["3"]) != 1 || len(seen["2"]) != 2 || seen["2"][0] == seen["2"][1] {
		t.Fatalf("handed over %v; want 1 and 3 once, and 2 again as a new event", seen)
	}
	w.plugin.handle = acknowledge
	w.must(0) // all were put off
	w.exec(`UPDATE request_system_events SET retry_at = now() WHERE plugin_id = $1`, w.owner.PluginID)
	first := ids(w.plugin.handed)
	w.plugin.handed = nil
	w.must(3)
	for _, event := range w.plugin.handed {
		if !slices.Contains(first, event.GetId()) {
			t.Fatalf("event %s for title %s changed its ID", event.GetId(), title(event))
		}
	}
	if n := w.waiting(); n != 0 {
		t.Fatalf("%d acknowledged events still wait", n)
	}
}

func TestOneServerDeliversDB(t *testing.T) {
	w := newWorld(t)
	var titles []string
	for i := range 120 { // more than two calls' worth
		titles = append(titles, strconv.Itoa(i))
	}
	w.changed(titles...)
	entered, resume := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	w.plugin.handle = func(batch []*pluginv1.RequestEvent) ([]string, error) {
		if calls.Add(1) == 1 {
			close(entered)
			<-resume
		}
		return ids(batch), nil
	}
	var first int
	var firstErr error
	var done sync.WaitGroup
	done.Go(func() { first, firstErr = w.deliver() })
	<-entered
	second, secondErr := w.deliver() // the other server, meanwhile
	close(resume)
	done.Wait()
	if second != 0 || secondErr != nil {
		t.Fatalf("the other server delivered %d, %v", second, secondErr)
	}
	if first != len(titles) || firstErr != nil || len(w.plugin.handed) != len(titles) {
		t.Fatalf("delivered %d, %v in %d hand-overs; want each of %d events once", first, firstErr, len(w.plugin.handed), len(titles))
	}

	// A server that died holding the turn holds it no longer than its call.
	w.changed("1")
	w.exec(`INSERT INTO request_system_turns AS t (plugin_id, capability_id, deliver_claim, deliver_until) VALUES ($1, $2, 'dead', now() + interval '1 minute')
		ON CONFLICT (plugin_id, capability_id) DO UPDATE SET deliver_claim = EXCLUDED.deliver_claim, deliver_until = EXCLUDED.deliver_until`,
		w.owner.PluginID, w.owner.CapabilityID)
	w.must(0)
	w.exec(`UPDATE request_system_turns SET deliver_until = now() WHERE plugin_id = $1`, w.owner.PluginID)
	w.must(1)

	// One whose plugin took so long to start that another server has the turn
	// hands over nothing.
	w.changed("2")
	handed := len(w.plugin.handed)
	late := func(context.Context) (requestsystem.Plugin, error) {
		w.exec(`UPDATE request_system_turns SET deliver_claim = 'another' WHERE plugin_id = $1`, w.owner.PluginID)
		return w.plugin, nil
	}
	if n, err := events.NewOutbox(w.pool).Deliver(t.Context(), w.owner, late, timeout); n != 0 || err != nil || len(w.plugin.handed) != handed {
		t.Fatalf("delivered %d, %v in %d hand-overs without the turn", n, err, len(w.plugin.handed)-handed)
	}
}

// An event that stops the plugin holds up no other, now or when it comes back.
func TestOneBadEventHoldsUpNoOtherDB(t *testing.T) {
	w := newWorld(t)
	w.changed("bad")
	w.changed("1", "2")
	w.plugin.handle = func(batch []*pluginv1.RequestEvent) ([]string, error) {
		if slices.ContainsFunc(batch, func(event *pluginv1.RequestEvent) bool { return title(event) == "bad" }) {
			return nil, errors.New("the plugin process ended")
		}
		return ids(batch), nil
	}
	pass := func(want int, fails bool) {
		t.Helper()
		w.exec(`UPDATE request_system_turns SET retry_at = NULL WHERE plugin_id = $1`, w.owner.PluginID)
		if n, err := w.deliver(); n != want || (err != nil) != fails {
			t.Fatalf("Deliver = %d, %v; want %d", n, err, want)
		}
	}
	pass(0, true) // all three together
	pass(0, true) // the bad one alone
	pass(2, false)
	w.exec(`UPDATE request_system_events SET retry_at = now() WHERE plugin_id = $1`, w.owner.PluginID)
	w.changed("3")
	pass(0, true)
	pass(0, true)
	pass(1, false)
	if n := w.count(`SELECT attempts FROM request_system_events WHERE plugin_id = $1`, w.owner.PluginID); n != 2 {
		t.Fatalf("the bad event counts %d attempts, want 2", n)
	}
}

func TestPluginDownForDaysDB(t *testing.T) {
	w := newWorld(t)
	down := errors.New("down")
	calls := 0
	w.plugin.handle = func([]*pluginv1.RequestEvent) ([]string, error) { calls++; return nil, down }
	for i := range 30 {
		w.changed("1", "2")
		if n, err := w.deliver(); n != 0 || !errors.Is(err, down) {
			t.Fatalf("Deliver = %d, %v; want the plugin's failure", n, err)
		}
		w.must(0) // it is left alone for a while
		if calls != i+1 {
			t.Fatalf("called %d times in %d rounds", calls, i+1)
		}
		wait := w.count(`SELECT extract(epoch FROM retry_at - now())::int FROM request_system_turns WHERE plugin_id = $1`, w.owner.PluginID)
		if wait < 4 || wait > 300 || i > 10 && wait < 290 {
			t.Fatalf("round %d: the next try is %d s away, want 5 s growing to 5 minutes", i, wait)
		}
		w.exec(`UPDATE request_system_turns SET retry_at = now() WHERE plugin_id = $1`, w.owner.PluginID)
	}
	if n := w.waiting(); n != 2 {
		t.Fatalf("%d events wait for 2 titles", n)
	}
	w.plugin.handle = acknowledge
	w.must(1) // the other was tried last, and waits a little of its own
	w.exec(`UPDATE request_system_events SET retry_at = now() WHERE plugin_id = $1`, w.owner.PluginID)
	w.must(1)
	w.changed("1")
	w.must(1) // and it is not left alone any more

	// Another plugin takes over.
	w.changed("1")
	if err := events.NewOutbox(w.pool).KeepOnly(t.Context(), &w.owner); err != nil || w.waiting() != 1 {
		t.Fatalf("the active plugin has %d events, %v; want 1", w.waiting(), err)
	}
	another := &requestsystem.Owner{PluginID: "another", CapabilityID: "requests"}
	// A server that still takes the last plugin for the active one.
	w.exec(`UPDATE request_system_settings SET plugin_id = $1, capability_id = $2`, w.owner.PluginID, w.owner.CapabilityID)
	t.Cleanup(func() { w.exec(`UPDATE request_system_settings SET plugin_id = NULL, capability_id = NULL`) })
	if err := events.NewOutbox(w.pool).KeepOnly(t.Context(), another); err != nil || w.waiting() != 1 {
		t.Fatalf("the plugin that just took over has %d events, %v; want 1", w.waiting(), err)
	}
	w.exec(`UPDATE request_system_settings SET plugin_id = NULL, capability_id = NULL`)
	if err := events.NewOutbox(w.pool).KeepOnly(t.Context(), another); err != nil || w.waiting() != 0 {
		t.Fatalf("a plugin that is no longer active has %d events, %v; want none", w.waiting(), err)
	}
}

// What happened once is still told to a plugin that becomes active again.
func TestRemovalsWaitForAnInactivePluginDB(t *testing.T) {
	w := newWorld(t)
	gone, stays := w.person(), w.person()
	w.request(gone, "1", "waiting")
	w.request(stays, "2", "waiting")
	w.changed("1")
	// The plugin that runs now has a request for the title as well.
	other := newWorld(t)
	other.request(stays, "2", "waiting")
	if err := events.WatchlistRemoved(t.Context(), w.pool, stays, "movie", map[string]string{"tmdb": "2"}); err != nil {
		t.Fatal(err)
	}
	w.exec(`DELETE FROM users WHERE id = $1`, gone.AccountID)
	for _, active := range []*requestsystem.Owner{nil, {PluginID: "another", CapabilityID: "requests"}} {
		if err := events.NewOutbox(w.pool).KeepOnly(t.Context(), active); err != nil {
			t.Fatal(err)
		}
	}
	other.must(1)
	w.must(2)
	var kinds []string
	for _, event := range w.plugin.handed {
		switch {
		case event.GetPersonRemoved().GetAccountId() == strconv.Itoa(gone.AccountID):
			kinds = append(kinds, "person")
		case event.GetWatchlistRemoved().GetAccountId() == strconv.Itoa(stays.AccountID):
			kinds = append(kinds, "watchlist")
		}
	}
	if slices.Sort(kinds); !slices.Equal(kinds, []string{"person", "watchlist"}) {
		t.Fatalf("the plugin was told %q when it came back, want both removals", kinds)
	}
}

// people are the person_removed events, as account and profile.
func (w *world) people() []string {
	w.t.Helper()
	w.plugin.handed = nil
	if _, err := w.deliver(); err != nil {
		w.t.Fatal(err)
	}
	var out []string
	for _, event := range w.plugin.handed {
		if gone := event.GetPersonRemoved(); gone != nil {
			out = append(out, gone.GetAccountId()+"/"+gone.GetProfileId())
		}
	}
	return out
}

func TestPersonRemovedDB(t *testing.T) {
	w := newWorld(t)
	stores := pgstore.NewPostgresProvider(w.pool)
	who, bystander := w.person(), w.person()
	second := w.profile(who.AccountID)
	without := w.profile(who.AccountID)
	w.request(who, "1", "ended")
	w.request(second, "1", "waiting")
	account := strconv.Itoa(who.AccountID)
	expect := func(when string, want ...string) {
		t.Helper()
		if got := w.people(); !slices.Equal(got, want) {
			t.Fatalf("%s: the plugin was told about %q, want %q", when, got, want)
		}
	}

	tx, err := w.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), `DELETE FROM users WHERE id = $1`, who.AccountID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	expect("a deletion that was rolled back")

	store, err := stores.ForUser(t.Context(), who.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	for _, profile := range []requestsystem.Person{without, second} {
		if _, err := store.DeleteProfile(t.Context(), profile.ProfileID); err != nil {
			t.Fatal(err)
		}
	}
	expect("two profiles, one with requests", account+"/"+second.ProfileID)

	users := auth.NewUserRepository(w.pool)
	for _, id := range []int{bystander.AccountID, who.AccountID} {
		if err := users.Delete(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}
	expect("two accounts, one with requests", account+"/")
}

// An account deleted while the plugin works on an event of theirs: neither
// waits for the other, and the plugin hears of the deletion next.
func TestAccountDeletedDuringDeliveryDB(t *testing.T) {
	w := newWorld(t)
	who, other := w.person(), w.person()
	w.request(who, "1", "waiting")
	w.request(other, "1", "waiting")
	off := func(person requestsystem.Person, tmdb string) {
		t.Helper()
		if err := events.WatchlistRemoved(t.Context(), w.pool, person, "movie", map[string]string{"tmdb": tmdb, "imdb": ""}); err != nil {
			t.Fatal(err)
		}
	}
	off(who, "1")
	off(who, "2") // never requested
	w.plugin.handle = func(batch []*pluginv1.RequestEvent) ([]string, error) {
		w.plugin.handle = acknowledge
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if err := auth.NewUserRepository(w.pool).Delete(ctx, who.AccountID); err != nil {
			t.Errorf("deleting the account during a delivery: %v", err)
		}
		return ids(batch), nil
	}
	if _, err := w.deliver(); err != nil {
		t.Fatal(err)
	}
	if len(w.plugin.handed) != 2 {
		t.Fatalf("handed over %v, want the watchlist and then the person", w.plugin.handed)
	}
	removed, gone := w.plugin.handed[0].GetWatchlistRemoved(), w.plugin.handed[1].GetPersonRemoved()
	if removed.GetProfileId() != who.ProfileID || removed.GetTitle().GetExternalIds()["tmdb"] != "1" || removed.GetTitle().GetName() != "Movie 1" {
		t.Errorf("first event = %v", w.plugin.handed[0])
	}
	if gone.GetAccountId() != strconv.Itoa(who.AccountID) || gone.GetProfileId() != "" {
		t.Errorf("second event = %v", w.plugin.handed[1])
	}
	if n := w.waiting(); n != 0 {
		t.Errorf("%d events still wait", n)
	}
}
