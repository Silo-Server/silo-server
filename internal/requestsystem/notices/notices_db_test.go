package notices_test

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/notifications"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
	"github.com/Silo-Server/silo-server/internal/requestsystem/notices"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// people is the permission settings: who may approve, and who is blocked.
type people struct {
	approvers []requestsystem.Person
	blocked   map[requestsystem.Person]bool
}

func (p *people) ResolveGrants(_ context.Context, _ pgx.Tx, _ requestsystem.Owner, person requestsystem.Person, _ string) (map[string]requestsystem.Grant, error) {
	if p.blocked[person] {
		return nil, nil
	}
	return map[string]requestsystem.Grant{requestsystem.PermissionRequest: {}}, nil
}

func (p *people) Approvers(context.Context, requestsystem.Owner, string) ([]requestsystem.Person, error) {
	return p.approvers, nil
}

// ratings knows no title's rating, or cannot say.
type ratings struct{ err error }

func (r *ratings) WithinRatingLimit(context.Context, requestsystem.Person, *pluginv1.RequestTitle, string) (bool, error) {
	return false, r.err
}

type settings struct{}

func (settings) Get(context.Context, string) (string, error) { return "", nil }

// earlier is what a person had access to a moment ago.
type earlier struct{ scope access.Scope }

func (e earlier) Resolve(context.Context, access.ResolveInput) (access.Scope, error) {
	return e.scope, nil
}

type world struct {
	t        *testing.T
	pool     *pgxpool.Pool
	system   *notifications.System
	scopes   *access.Resolver
	owner    requestsystem.Owner
	people   *people
	ratings  *ratings
	notifier *notices.Notifier
	who      requestsystem.Person
	tmdb     string
	record   string
}

func newWorld(t *testing.T) *world {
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
	w := &world{
		t: t, pool: pool, owner: requestsystem.Owner{PluginID: "test." + uuid.NewString(), CapabilityID: "requests"},
		people: &people{blocked: map[requestsystem.Person]bool{}}, ratings: &ratings{}, tmdb: uuid.NewString(),
	}
	stores := pgstore.NewPostgresProvider(pool)
	users := auth.NewUserRepository(pool)
	w.scopes = access.NewResolver(users, stores, nil)
	w.system = notifications.NewSystem(pool, settings{}, stores, w.scopes, users, events.NewHub("test", nil), nil, nil, nil, nil)
	w.notifier = notices.New(pool, w.system, w.scopes, w.people, w.ratings)
	w.who = w.person()
	w.record = uuid.NewString()
	w.exec(`INSERT INTO request_system_records (id, plugin_id, capability_id, user_id, profile_id, media_type, external_ids, title_keys,
			name, year, seasons, permissions, approval, approved_permissions, phase, label, detail, reason, content, unique_keys, data)
		VALUES ($1, $2, $3, $4, $5, 'movie', $6, $7, 'Film', 2026, '{}', '{request}', 'not_needed', '{}', 'ended', '', '', 'No room', '{}', '{}', '')`,
		w.record, w.owner.PluginID, w.owner.CapabilityID, w.who.AccountID, w.who.ProfileID,
		map[string]string{"tmdb": w.tmdb}, []string{"movie:tmdb:" + w.tmdb})
	return w
}

func (w *world) exec(query string, args ...any) {
	w.t.Helper()
	if _, err := w.pool.Exec(context.WithoutCancel(w.t.Context()), query, args...); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) id(query string, args ...any) int {
	w.t.Helper()
	var id int
	if err := w.pool.QueryRow(w.t.Context(), query, args...).Scan(&id); err != nil {
		w.t.Fatal(err)
	}
	return id
}

func (w *world) person() requestsystem.Person {
	w.t.Helper()
	name := "notices-" + uuid.NewString()
	person := requestsystem.Person{ProfileID: uuid.NewString()}
	person.AccountID = w.id(`INSERT INTO users (username, email, password_hash, role) VALUES ($1, $2, 'x', 'user') RETURNING id`, name, name+"@example.test")
	w.t.Cleanup(func() { w.exec(`DELETE FROM users WHERE id = $1`, person.AccountID) })
	w.exec(`INSERT INTO user_profiles (user_id, id, name) VALUES ($1, $2, $2)`, person.AccountID, person.ProfileID)
	return person
}

func (w *world) set(person requestsystem.Person, column, value string) {
	w.t.Helper()
	w.exec(`UPDATE user_profiles SET `+column+` = $3 WHERE user_id = $1 AND id = $2`, person.AccountID, person.ProfileID, value)
}

func (w *world) notify(audience, kind, key string) error {
	return w.notifier.NotifyRequest(w.t.Context(), w.owner, &pluginv1.NotifyRequestRequest{
		RecordId: w.record, Audience: audience, Kind: kind, Text: "What the plugin says", DedupeKey: key,
	})
}

func (w *world) must(audience, kind, key string) {
	w.t.Helper()
	if err := w.notify(audience, kind, key); err != nil {
		w.t.Fatal(err)
	}
}

// inbox lists a person's notices by type.
func (w *world) inbox(person requestsystem.Person) []string {
	w.t.Helper()
	rows, err := w.pool.Query(w.t.Context(), `SELECT type FROM notification_deliveries WHERE user_id = $1 AND profile_id = $2 ORDER BY type`,
		person.AccountID, person.ProfileID)
	if err != nil {
		w.t.Fatal(err)
	}
	types, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		w.t.Fatal(err)
	}
	return types
}

func (w *world) expect(when string, person requestsystem.Person, want ...string) {
	w.t.Helper()
	if got := w.inbox(person); !slices.Equal(got, want) {
		w.t.Fatalf("%s: inbox = %q, want %q", when, got, want)
	}
}

func TestNoticeOncePerKeyDB(t *testing.T) {
	w := newWorld(t)
	w.must("requester", "declined", "first")
	w.must("requester", "declined", "first")
	w.expect("the same key", w.who, "request.declined")
	var said string
	if err := w.pool.QueryRow(t.Context(), `SELECT concat_ws('|', reason_flags->>'title', reason_flags->>'message', reason_flags->>'reason', reason_flags ? 'request_id')
		FROM notification_deliveries WHERE user_id = $1`, w.who.AccountID).Scan(&said); err != nil || said != "Film|What the plugin says|No room|f" {
		t.Fatalf("the notice says %q, %v", said, err)
	}
	// The plugin asks again after the server stopped between the inbox row
	// and its note, and after the inbox was cleaned up.
	w.exec(`DELETE FROM request_system_notices WHERE record_id = $1`, w.record)
	w.must("requester", "declined", "first")
	w.expect("a call that was cut short", w.who, "request.declined")
	w.must("requester", "declined", "second")
	w.expect("another key", w.who, "request.declined", "request.declined")
	w.exec(`DELETE FROM notification_deliveries WHERE user_id = $1`, w.who.AccountID)
	w.must("requester", "declined", "first")
	w.expect("a notice that is long gone", w.who)

	w.owner.PluginID = "another"
	if err := w.notify("requester", "declined", "third"); !errors.Is(err, requestsystem.ErrRecordNotFound) {
		t.Fatalf("another plugin's record: %v, want ErrRecordNotFound", err)
	}
}

// Who hears of a request, and who is left out.
func TestNoticeAudienceDB(t *testing.T) {
	w := newWorld(t)
	approver, silent, child := w.person(), w.person(), w.person()
	w.people.approvers = []requestsystem.Person{w.who, silent, child, approver}
	w.exec(`INSERT INTO notification_preferences (user_id, profile_id, enabled) VALUES ($1, $2, false)`, silent.AccountID, silent.ProfileID)
	w.set(child, "max_content_rating", "PG")
	w.must("approvers", "submitted", "new")
	w.expect("an approver", approver, "request.update")
	w.expect("notifications off", silent)
	w.expect("a title of unknown rating over a limit", child)
	w.expect("the requester, who may approve", w.who)

	// A rating that cannot be looked up right now keeps nobody else waiting
	// and can be asked for again.
	w.ratings.err = errors.New("unavailable")
	late := w.person()
	w.people.approvers = append(w.people.approvers, late)
	if err := w.notify("approvers", "submitted", "new"); !errors.Is(err, w.ratings.err) {
		t.Fatalf("notify = %v, want the failed lookup", err)
	}
	w.expect("a new approver", late, "request.update")
	w.expect("an approver who was told", approver, "request.update")

	w.people.blocked[w.who] = true
	w.must("requester", "approved", "yes")
	w.expect("a blocked requester", w.who)
	delete(w.people.blocked, w.who)
	w.must("requester", "approved", "yes")
	w.must("requester", "failed", "no")
	w.expect("a requester", w.who, "request.approved", "request.update")
}

// "Available" means the person can open it.
func TestAvailableNeedsAccessDB(t *testing.T) {
	w := newWorld(t)
	w.must("requester", "available", "here")
	w.expect("not in the library", w.who)
	item := w.addMovie()

	scope, err := w.scopes.Resolve(t.Context(), access.ResolveInput{UserID: w.who.AccountID, ProfileID: w.who.ProfileID, SkipPINVerification: true})
	if err != nil {
		t.Fatal(err)
	}
	w.set(w.who, "library_restrictions_enabled", "true")
	w.must("requester", "available", "here")
	w.expect("in a library they may not see", w.who)
	now := w.notifier
	w.notifier = notices.New(w.pool, w.system, earlier{scope}, w.people, w.ratings)
	w.must("requester", "available", "here")
	w.expect("they lost it while they were being told", w.who)
	w.notifier = now
	w.set(w.who, "library_restrictions_enabled", "false")
	w.must("requester", "available", "here")
	w.expect("now they can open it", w.who, "request.fulfilled")
	if n := w.id(`SELECT count(*) FROM notification_deliveries WHERE user_id = $1 AND series_id = $2`, w.who.AccountID, item); n != 1 {
		t.Fatal("the notice does not name the item it opens")
	}
}

func (w *world) addMovie() string {
	t := w.t
	t.Helper()
	library := w.id(`INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, uuid.NewString())
	t.Cleanup(func() { w.exec(`DELETE FROM media_folders WHERE id = $1`, library) })
	item := "test-" + w.tmdb
	w.exec(`INSERT INTO media_items (content_id, type, title, tmdb_id, status) VALUES ($1, 'movie', 'Film', $2, 'matched')`, item, w.tmdb)
	t.Cleanup(func() { w.exec(`DELETE FROM media_items WHERE content_id = $1`, item) })
	w.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, item, library)
	w.exec(`INSERT INTO media_files (media_folder_id, content_id, file_path) VALUES ($1, $2, $2)`, library, item)
	return item
}

// A follower hears only that a title they can open has arrived. Their
// eligibility is independent of the requester's, including on retries.
func TestFollowerAvailabilityDB(t *testing.T) {
	w := newWorld(t)
	item := w.addMovie()
	w.exec(`UPDATE request_system_records SET phase = 'working', name = 'private' WHERE id = $1`, w.record)
	follower, blocked, silent, hidden := w.person(), w.person(), w.person(), w.person()
	for _, p := range []requestsystem.Person{follower, blocked, silent, hidden} {
		w.exec(`INSERT INTO request_system_follows (record_id, user_id, profile_id) VALUES ($1, $2, $3)`, w.record, p.AccountID, p.ProfileID)
	}
	w.people.blocked[blocked] = true
	w.exec(`INSERT INTO notification_preferences (user_id, profile_id, enabled) VALUES ($1, $2, false)`, silent.AccountID, silent.ProfileID)
	w.set(hidden, "library_restrictions_enabled", "true")
	w.must("requester", "declined", "private")
	w.must("approvers", "available", "private")
	w.expect("other notices", follower)
	w.people.blocked[w.who] = true
	w.must("requester", "available", "private-version-one")
	w.must("requester", "available", "private-version-two")
	w.expect("requester now blocked", w.who, "request.declined")
	w.expect("follower", follower, "request.fulfilled")
	w.expect("no request grant", blocked)
	w.expect("notifications off", silent)
	w.expect("no library access", hidden)
	if n := w.id(`SELECT count(*) FROM notification_deliveries d
		JOIN request_system_follows f ON f.user_id = d.user_id AND f.profile_id = d.profile_id
		WHERE d.user_id = $1 AND d.series_id = $2 AND d.reason_flags->>'follower' = 'true'
		  AND d.reason_flags->>'record_id' = f.id::text
		  AND NOT d.reason_flags ?| ARRAY['message','reason','title','year']
		  AND d.reason_flags::text NOT LIKE '%private%'`, follower.AccountID, item); n != 1 {
		t.Fatal("follower notice exposed request data or omitted the library item")
	}
}

// A type the library does not have is announced on the plugin's word, within
// the rating limit.
func TestAvailableOfAnUntrackedTypeDB(t *testing.T) {
	w := newWorld(t)
	w.exec(`UPDATE request_system_records SET media_type = 'music', external_ids = '{"musicbrainz": "1"}', content_rating = 'PG' WHERE id = $1`, w.record)
	w.must("requester", "available", "here")
	w.expect("nothing to look for in the library", w.who, "request.fulfilled")
	rows, err := w.system.Deliveries.RecentUnread(t.Context(), w.who.AccountID, w.who.ProfileID, 1)
	if err != nil || len(rows) != 1 || notifications.BuildNotificationDisplay(rows[0]).Title != "Film is now available" {
		t.Fatalf("the notice does not name the title: %+v, %v", rows, err)
	}
}
