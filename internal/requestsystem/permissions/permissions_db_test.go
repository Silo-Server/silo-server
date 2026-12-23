package permissions_test

import (
	"bytes"
	"context"
	"errors"
	"maps"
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

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
	"github.com/Silo-Server/silo-server/internal/requestsystem/permissions"
	"github.com/Silo-Server/silo-server/internal/secret"
)

const (
	movie, series = "movie", "series"
	uhd, approver = "request.4k", "request.approve"
	dub           = "dub" // the test plugin's own permission

	inherit, off, approval, allowed = permissions.LevelInherit, permissions.LevelOff, permissions.LevelApproval, permissions.LevelAllowed

	suggestAllowed = pluginv1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_ALLOWED
	waiting        = pluginv1.RequestPhase_REQUEST_PHASE_WAITING
	working        = pluginv1.RequestPhase_REQUEST_PHASE_WORKING
	kindCreate     = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_CREATE
	kindApprove    = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_APPROVE
)

type (
	person  = requestsystem.Person
	scope   = permissions.Scope
	setting = permissions.Setting
)

// world is a server with requests on, approved by themselves and without a
// limit, and one request system that declares 4K and dub.
type world struct {
	t     *testing.T
	pool  *pgxpool.Pool
	perms *permissions.Store
	store *requestsystem.Store
	owner requestsystem.Owner
	next  int
}

func connect(t *testing.T) (*pgxpool.Pool, *secret.Cipher) {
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
	cipher, err := secret.New(bytes.Repeat([]byte("k"), secret.MinMasterKeyLen))
	if err != nil {
		t.Fatal(err)
	}
	return pool, cipher
}

func newWorld(t *testing.T) *world {
	t.Helper()
	pool, cipher := connect(t)
	w := &world{t: t, pool: pool, perms: permissions.NewStore(pool)}
	w.store = requestsystem.NewStore(pool, cipher, w.perms)
	w.owner = requestsystem.Owner{PluginID: "test." + uuid.NewString(), CapabilityID: "requests"}
	w.exec(`DELETE FROM request_permission_scopes WHERE group_id IS NULL AND user_id IS NULL`)
	w.server(true, true, 1000)
	w.observe(w.owner, declare(uhd), declare(dub))
	return w
}

func (w *world) exec(query string, args ...any) {
	w.t.Helper()
	if _, err := w.pool.Exec(w.t.Context(), query, args...); err != nil {
		w.t.Fatal(err)
	}
}

// server sets the request settings the built-in request system uses.
func (w *world) server(enabled, automatic bool, perWeek int) {
	w.t.Helper()
	w.exec(`INSERT INTO request_settings (id, requests_enabled, global_auto_approval_enabled, global_max_requests, global_window_days)
		VALUES (true, $1, $2, $3, 7) ON CONFLICT (id) DO UPDATE SET requests_enabled = $1, global_auto_approval_enabled = $2,
		global_max_requests = $3, global_window_days = 7`, enabled, automatic, perWeek)
}

func declare(key string, mediaTypes ...string) *pluginv1.RequestPermission {
	return &pluginv1.RequestPermission{Key: key, Name: "Permission " + key, MediaTypes: mediaTypes, Suggested: suggestAllowed}
}

func (w *world) observe(owner requestsystem.Owner, declared ...*pluginv1.RequestPermission) {
	w.t.Helper()
	if err := w.describe(owner, []string{movie, series}, declared...); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) describe(owner requestsystem.Owner, mediaTypes []string, declared ...*pluginv1.RequestPermission) error {
	return pgx.BeginFunc(w.t.Context(), w.pool, func(tx pgx.Tx) error {
		names := map[string]string{}
		for _, mediaType := range mediaTypes {
			if mediaType != movie && mediaType != series {
				names[mediaType] = "Name of " + mediaType
			}
		}
		return permissions.Observe(w.t.Context(), tx, owner, &pluginv1.DescribeRequestSystemResponse{
			MediaTypes: mediaTypes, MediaTypeNames: names, Permissions: declared, Ready: true,
		})
	})
}

func (w *world) group() int64 {
	w.t.Helper()
	var id int64
	if err := w.pool.QueryRow(w.t.Context(), `INSERT INTO access_groups (name) VALUES ($1) RETURNING id`, uuid.NewString()).Scan(&id); err != nil {
		w.t.Fatal(err)
	}
	return id
}

// account adds an account and its main profile.
func (w *world) account(role string, group int64) person {
	w.t.Helper()
	name := "rp-" + uuid.NewString()
	var id int
	if err := w.pool.QueryRow(w.t.Context(), `INSERT INTO users (username, email, password_hash, role, access_group_id)
		VALUES ($1, $2, 'x', $3, nullif($4::bigint, 0)) RETURNING id`, name, name+"@example.test", role, group).Scan(&id); err != nil {
		w.t.Fatal(err)
	}
	return w.profile(id, true)
}

func (w *world) profile(account int, primary bool) person {
	w.t.Helper()
	who := person{AccountID: account, ProfileID: uuid.NewString()}
	w.exec(`INSERT INTO user_profiles (user_id, id, name, is_primary) VALUES ($1, $2, $2, $3)`, account, who.ProfileID, primary)
	return who
}

func say(permission, mediaType string, level permissions.Level) setting {
	return setting{Permission: permission, MediaType: mediaType, Level: level, LimitMode: requests.LimitModeInherit}
}

func limited(s setting, requestsPer, days int) setting {
	s.LimitMode, s.MaxRequests, s.WindowDays = requests.LimitModeCustom, &requestsPer, &days
	return s
}

// set replaces a scope's settings.
func (w *world) set(where scope, settings ...setting) *permissions.Settings {
	w.t.Helper()
	if where == (scope{}) {
		for i := range settings {
			if settings[i].LimitMode == requests.LimitModeInherit && settings[i].Permission != approver {
				settings[i].LimitMode = requests.LimitModeUnlimited
			}
		}
	}
	saved, err := w.perms.ReplaceSettings(w.t.Context(), w.owner, where, settings, permissions.AnyRevision, auth.ActingProfile{})
	if err != nil {
		w.t.Fatalf("setting %+v: %v", where, err)
	}
	return saved
}

func account(who person) scope { return scope{AccountID: who.AccountID} }
func profile(who person) scope { return scope{AccountID: who.AccountID, ProfileID: who.ProfileID} }

// fresh is a record of a title nobody asked for yet.
func (w *world) fresh(mediaType string, uses ...string) *pluginv1.RequestRecord {
	w.next++
	return &pluginv1.RequestRecord{
		Title: &pluginv1.RequestTitle{MediaType: mediaType, ExternalIds: map[string]string{"tmdb": strconv.Itoa(w.next)}, Name: "Title", Year: 2026},
		Phase: waiting, Permissions: uses,
	}
}

func (w *world) act(owner requestsystem.Owner, who person, kind pluginv1.RequestActionKind, about *pluginv1.RequestRecord) string {
	w.t.Helper()
	req := &pluginv1.RequestActionRequest{
		Viewer: &pluginv1.RequestViewer{AccountId: strconv.Itoa(who.AccountID), ProfileId: who.ProfileID},
		Kind:   kind, IdempotencyKey: uuid.NewString(),
	}
	if kind == kindCreate {
		req.Title = about.GetTitle()
	} else {
		req.RecordId, req.RecordRevision = about.GetId(), about.GetRevision()
	}
	start, err := w.store.StartAction(w.t.Context(), owner, req, requestsystem.Source{}, time.Minute)
	if err != nil || start.Status != requestsystem.ActionRun {
		w.t.Fatalf("StartAction = %+v, %v", start, err)
	}
	return start.Token
}

func write(record *pluginv1.RequestRecord) []*pluginv1.RequestRecordWrite {
	if record.GetId() == "" {
		return []*pluginv1.RequestRecordWrite{{Write: &pluginv1.RequestRecordWrite_Create{Create: record}}}
	}
	return []*pluginv1.RequestRecordWrite{{Write: &pluginv1.RequestRecordWrite_Update{Update: record}}}
}

// verdict is what a commit came to: "allowed", "approval" for a request that
// waits for one, or what refused it and over which permission.
func verdict(t *testing.T, response *pluginv1.CommitRequestRecordsResponse, err error) string {
	t.Helper()
	if err != nil {
		t.Errorf("commit: %v", err)
		return "error"
	}
	switch problem := response.GetProblem(); problem.GetCode() {
	case pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_UNSPECIFIED:
	case pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_PERMISSION:
		return "no " + problem.GetPermission()
	case pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_LIMIT:
		return "limit " + problem.GetPermission()
	default:
		return problem.GetCode().String()
	}
	if response.GetRecords()[0].GetApproval() == pluginv1.RequestApproval_REQUEST_APPROVAL_PENDING {
		return "approval"
	}
	return "allowed"
}

func (w *world) commitAs(owner requestsystem.Owner, token string, record *pluginv1.RequestRecord) (*pluginv1.RequestRecord, string) {
	w.t.Helper()
	response, err := w.store.Commit(w.t.Context(), owner, &pluginv1.CommitRequestRecordsRequest{ActToken: token, Writes: write(record)})
	got := verdict(w.t, response, err)
	if len(response.GetRecords()) == 0 {
		return nil, got
	}
	return response.GetRecords()[0], got
}

// ask makes a request the way a plugin does and returns what came of it.
func (w *world) ask(who person, mediaType string, uses ...string) string {
	w.t.Helper()
	record := w.fresh(mediaType, uses...)
	_, got := w.commitAs(w.owner, w.act(w.owner, who, kindCreate, record), record)
	return got
}

func (w *world) want(want string, who person, mediaType string, uses ...string) {
	w.t.Helper()
	if got := w.ask(who, mediaType, uses...); got != want {
		w.t.Fatalf("a %s with %v = %q, want %q", mediaType, uses, got, want)
	}
}

// decide has who approve the record, which starts with it.
func (w *world) decide(who person, record *pluginv1.RequestRecord) string {
	w.t.Helper()
	next := proto.CloneOf(record)
	next.Phase = working
	_, got := w.commitAs(w.owner, w.act(w.owner, who, kindApprove, record), next)
	return got
}

// A person allowed 1080p only gets it, whatever the server, their group and
// their other permissions say, and each nearer scope wins over the next.
func TestScopesOverrideDB(t *testing.T) {
	w := newWorld(t)
	group := w.group()
	who := w.account("user", group)

	w.want("no "+uhd, who, movie, uhd)
	w.want("no "+dub, who, movie, dub)
	w.set(scope{}, say(uhd, movie, allowed))
	w.want("allowed", who, movie, uhd)
	w.want("no "+uhd, who, series, uhd) // movies only
	w.set(scope{GroupID: group}, say(uhd, movie, approval), say(uhd, series, allowed))
	w.want("approval", who, movie, uhd)
	w.want("allowed", who, series, uhd)
	w.want("allowed", w.account("user", w.group()), movie, uhd)

	w.set(account(who), say(uhd, movie, off), say(uhd, series, off), say(dub, movie, allowed))
	for _, mediaType := range []string{movie, series} {
		w.want("no "+uhd, who, mediaType, uhd)
		w.want("allowed", who, mediaType)
	}
	w.want("no "+uhd, who, movie, dub, uhd)
	w.want("allowed", who, movie, dub)
	w.set(account(who), say(uhd, movie, allowed))
	w.want("allowed", who, movie, uhd)

	// A limit defers separately from the level.
	w.set(scope{GroupID: group}, limited(say(uhd, movie, approval), 2, 30))
	w.want("limit "+uhd, who, movie, uhd)
	unlimited := say(uhd, movie, allowed)
	unlimited.LimitMode = requests.LimitModeUnlimited
	w.set(account(who), unlimited)
	w.want("allowed", who, movie, uhd)
}

// A profile narrows its account and never widens it, even with a setting
// nothing in Silo would store.
func TestProfileOnlyNarrowsDB(t *testing.T) {
	w := newWorld(t)
	parent := w.account("user", 0)
	child := w.profile(parent.AccountID, false)
	w.set(account(parent), limited(say(uhd, movie, approval), 3, 7), say(uhd, series, allowed))

	w.set(profile(child), say(uhd, series, off), limited(say(uhd, movie, inherit), 1, 7))
	w.want("no "+uhd, child, series, uhd)
	w.want("allowed", parent, series, uhd)
	w.want("approval", child, movie, uhd)
	w.want("limit "+uhd, child, movie, uhd)
	w.want("approval", parent, movie, uhd)

	w.exec(`UPDATE request_permission_settings st SET level = 'allowed', limit_mode = 'custom', max_requests = 99, window_days = 1
		FROM request_permission_scopes sc WHERE sc.id = st.scope_id AND sc.profile_id = $1`, child.ProfileID)
	w.want("approval", child, movie, uhd)
	w.want("limit "+uhd, child, movie, uhd) // the account's three are used up
	w.set(account(parent), say(uhd, series, off))
	w.want("no "+uhd, child, series, uhd)
	w.want("no "+uhd, child, movie, uhd)
}

// "request" follows the settings the built-in request system has, and its
// limit counts movies and series together as it does there.
func TestRequestFollowsExistingSettingsDB(t *testing.T) {
	w := newWorld(t)
	group := w.group()
	who := w.account("user", group)
	child := w.profile(who.AccountID, false)

	w.server(true, false, 2)
	w.want("approval", who, movie)
	w.want("approval", child, series)
	w.want("limit request", who, movie)
	w.want("limit request", who, series)
	w.exec(`INSERT INTO request_group_limits (group_id, limit_mode, max_requests, window_days, approval_mode) VALUES ($1, 'custom', 3, 7, 'auto')`, group)
	w.want("allowed", who, series)
	w.want("limit request", who, movie)
	w.exec(`INSERT INTO request_user_limits (user_id, limit_mode, approval_mode) VALUES ($1, 'unlimited', 'manual')`, who.AccountID)
	w.want("approval", who, movie)
	// The built-in limits take any window.
	w.exec(`UPDATE request_user_limits SET limit_mode = 'custom', max_requests = 99, window_days = 2147483647 WHERE user_id = $1`, who.AccountID)
	w.want("approval", who, movie)

	w.set(account(who), say(approver, movie, allowed))
	pending, _ := w.commitAs(w.owner, w.actFor(who, w.next+1), w.fresh(movie))
	w.exec(`UPDATE user_profiles SET requests_blocked = true WHERE id = $1`, child.ProfileID)
	w.want("no request", child, movie)
	w.want("approval", who, movie)
	w.exec(`UPDATE users SET requests_allowed = false WHERE id = $1`, who.AccountID)
	w.want("no request", who, movie)
	if got := w.decide(who, pending); got != "no "+approver {
		t.Fatalf("a blocked account approving = %q", got)
	}
	w.exec(`UPDATE users SET requests_allowed = NULL WHERE id = $1`, who.AccountID)
	w.exec(`UPDATE access_groups SET requests_allowed = false WHERE id = $1`, group)
	w.want("no request", who, movie)
	w.exec(`UPDATE users SET requests_allowed = true WHERE id = $1`, who.AccountID)
	w.want("approval", who, movie)
	w.server(false, true, 1000)
	w.want("no request", who, movie)
}

// A setting for one media type wins over the request settings of its own scope
// and of every scope around it, and a type with its own limit is counted apart.
// The types are whatever the plugin takes.
func TestRequestRulesPerTypeDB(t *testing.T) {
	const music = "music"
	w := newWorld(t)
	if err := w.describe(w.owner, []string{movie, series, music}); err != nil {
		t.Fatal(err)
	}
	group := w.group()
	who, admin := w.account("user", group), w.account("admin", 0)
	child := w.profile(who.AccountID, false)
	same := func(s setting) setting { s.LimitMode = requests.LimitModeInherit; return s }
	server := func(settings ...setting) {
		t.Helper()
		if _, err := w.perms.ReplaceSettings(t.Context(), w.owner, scope{}, settings, permissions.AnyRevision, auth.ActingProfile{}); err != nil {
			t.Fatal(err)
		}
	}
	used := func(want int) {
		t.Helper()
		if got, err := w.perms.RequestsUsed(t.Context(), w.owner, who.AccountID, 7); err != nil || got != want {
			t.Fatalf("the shared limit counts %d, %v; want %d", got, err, want)
		}
	}

	// Without a setting every type follows the request settings, together.
	w.server(true, true, 3)
	w.want("allowed", who, movie)
	w.want("allowed", child, series)
	w.want("allowed", who, music)
	w.want("limit request", who, movie)
	used(3)

	// A type with its own limit leaves the shared one to the others.
	server(limited(say("request", series, approval), 2, 7), say("request", music, off))
	used(2)
	w.want("allowed", who, movie)
	w.want("limit request", child, movie)
	w.want("approval", child, series)
	w.want("limit request", who, series)
	w.want("no request", who, music)
	used(3)
	held, err := w.perms.Effective(t.Context(), w.owner, who)
	if err != nil {
		t.Fatal(err)
	}
	left := map[string]int{}
	for _, one := range held {
		left[one.MediaType+" "+string(one.Level)] = one.AccountLimit.Remaining
	}
	if want := map[string]int{"movie allowed": 0, "series approval": 0}; !maps.Equal(left, want) {
		t.Fatalf("shown as %v, want %v", left, want)
	}
	// It holds back everyone but an administrator, whose own account can.
	w.want("allowed", admin, music)
	w.want("allowed", admin, series)
	w.set(account(admin), same(say("request", series, off)))
	w.want("no request", admin, series)

	// A nearer scope wins, whether it speaks of the type or of all of them.
	w.exec(`INSERT INTO request_group_limits (group_id, limit_mode, max_requests, window_days, approval_mode) VALUES ($1, 'custom', 100, 7, 'inherit')`, group)
	w.want("approval", who, series)
	w.exec(`UPDATE request_group_limits SET approval_mode = 'auto' WHERE group_id = $1`, group)
	w.want("allowed", who, series)
	w.want("allowed", who, music)
	w.set(scope{GroupID: group}, same(say("request", music, approval)))
	w.want("approval", who, music)
	w.set(account(who), limited(say("request", music, allowed), 0, 7))
	w.want("limit request", who, music)
	w.want("allowed", who, series)

	// A block stands whatever a type says, and a profile has no such setting.
	w.exec(`UPDATE user_profiles SET requests_blocked = true WHERE id = $1`, child.ProfileID)
	w.want("no request", child, series)
	for name, bad := range map[string]struct {
		where scope
		what  setting
	}{
		"for a profile":     {profile(child), same(say("request", movie, off))},
		"a type not taken":  {scope{}, same(say("request", "book", off))},
		"approve, inherits": {scope{}, say(approver, movie, inherit)},
	} {
		if _, err := w.perms.ReplaceSettings(t.Context(), w.owner, bad.where, []setting{bad.what}, permissions.AnyRevision, auth.ActingProfile{}); err == nil {
			t.Errorf("%s was saved", name)
		}
	}

	// A type the plugin gives up keeps its name, its requests and who decides
	// on them.
	w.observe(w.owner)
	if catalog, err := w.perms.Catalog(t.Context(), w.owner); err != nil || catalog.MediaTypeNames[music] != "Name of music" || slices.Contains(catalog.MediaTypes, music) {
		t.Fatalf("catalog = %+v, %v", catalog, err)
	}
	if held, err = w.perms.Effective(t.Context(), w.owner, admin); err != nil || len(permissions.ViewerGrants(held, music)) == 0 {
		t.Fatalf("an administrator holds nothing for a former type: %+v, %v", held, err)
	}
}

// A restore that changes what a media type may be asked for counts as one that
// may widen it, and one that does not does not.
func TestRequestRuleComparedDB(t *testing.T) {
	w := newWorld(t)
	who := w.account("user", 0)
	read := func() permissions.Policy {
		t.Helper()
		var out permissions.Policy
		if err := pgx.BeginFunc(t.Context(), w.pool, func(tx pgx.Tx) (err error) {
			out, _, err = permissions.ReadAuthority(t.Context(), tx, &models.User{ID: who.AccountID, Role: "user"})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}
	open := read()
	w.set(account(who), say("request", series, off))
	closed := read()
	if !open.WiderThan(closed) || closed.WiderThan(read()) || open.WiderThan(open) {
		t.Fatal("a setting that turns series off is not told from none")
	}

	// An approval or a limit of the account's own overrules what the server
	// says of a type. Without it the same settings allow more, though the
	// request limits alone come to the same.
	w.server(true, false, 5)
	w.set(account(who))
	w.set(scope{}, limited(say("request", movie, allowed), 50, 7))
	loose := read()
	for _, own := range []string{`'inherit', NULL, NULL, 'manual'`, `'custom', 5, 7, 'inherit'`} {
		w.exec(`INSERT INTO request_user_limits (user_id, limit_mode, max_requests, window_days, approval_mode) VALUES ($1, `+own+`)`, who.AccountID)
		strict := read()
		if !loose.WiderThan(strict) || strict.WiderThan(read()) {
			t.Errorf("without %s of its own the account is not seen to be allowed more", own)
		}
		w.exec(`DELETE FROM request_user_limits WHERE user_id = $1`, who.AccountID)
	}
}

// actFor starts a create for the movie fresh will number next.
func (w *world) actFor(who person, number int) string {
	return w.act(w.owner, who, kindCreate, &pluginv1.RequestRecord{
		Title: &pluginv1.RequestTitle{MediaType: movie, ExternalIds: map[string]string{"tmdb": strconv.Itoa(number)}},
	})
}

// Administrators approve and hold what is declared; anyone else approves only
// when told so, and only as their household's main profile.
func TestApproversAndAdministratorsDB(t *testing.T) {
	w := newWorld(t)
	w.server(true, false, 1000)
	who, admin := w.account("user", 0), w.account("admin", 0)
	helper := w.account("user", 0)
	child, adminChild := w.profile(helper.AccountID, false), w.profile(admin.AccountID, false)
	pending := func(mediaType string) *pluginv1.RequestRecord {
		record := w.fresh(mediaType)
		record, got := w.commitAs(w.owner, w.act(w.owner, who, kindCreate, record), record)
		if got != "approval" {
			t.Fatalf("a request to approve = %q", got)
		}
		return record
	}
	refused := func(by person, mediaType string) {
		t.Helper()
		if got := w.decide(by, pending(mediaType)); got != "no "+approver {
			t.Fatalf("approving a %s = %q, want it refused", mediaType, got)
		}
	}
	approves := func(by person, mediaType string) {
		t.Helper()
		if got := w.decide(by, pending(mediaType)); got != "allowed" {
			t.Fatalf("approving a %s = %q, want it approved", mediaType, got)
		}
	}
	refused(helper, movie)
	w.set(account(helper), say(approver, movie, allowed))
	approves(helper, movie)
	refused(helper, series)
	refused(child, movie)
	refused(adminChild, movie)
	approves(admin, series)

	// No limit caps an administrator, whose own account can still say no.
	w.set(scope{}, limited(say(uhd, movie, off), 0, 7))
	w.want("approval", admin, movie, uhd, dub)
	w.want("no "+uhd, adminChild, movie, uhd)
	w.set(scope{}, limited(say(uhd, movie, approval), 0, 7))
	w.want("approval", adminChild, movie, uhd)
	w.want("limit "+uhd, who, movie, uhd)
	w.set(account(admin), limited(say(uhd, movie, approval), 0, 7), say(uhd, series, off))
	w.want("approval", admin, movie, uhd)
	w.want("no "+uhd, admin, series, uhd)
	// A block keeps one from asking and not from the queue.
	open := pending(movie)
	w.exec(`UPDATE users SET requests_allowed = false WHERE id = $1`, admin.AccountID)
	w.want("no request", admin, movie)
	if got := w.decide(admin, open); got != "allowed" {
		t.Fatalf("a blocked administrator approving = %q", got)
	}
}

// Approvers and ResolveGrants name the same people, at every scope and for
// everyone a scope leaves out.
func TestApproversDB(t *testing.T) {
	w := newWorld(t)
	helpers, plain := w.group(), w.group()
	admin, offAdmin, disabledAdmin := w.account("admin", 0), w.account("admin", 0), w.account("admin", 0)
	blockedAdmin, blockedAdminProfile := w.account("admin", 0), w.account("admin", 0)
	admins := []person{admin, offAdmin, blockedAdmin, blockedAdminProfile}
	inGroup, optedOut, outside := w.account("user", helpers), w.account("user", helpers), w.account("user", plain)
	own, blocked, blockedProfile, disabled := w.account("user", plain), w.account("user", plain), w.account("user", plain), w.account("user", plain)
	children := []person{w.profile(admin.AccountID, false), w.profile(own.AccountID, false)}
	everyone := append([]person{admin, offAdmin, disabledAdmin, blockedAdmin, blockedAdminProfile, inGroup, optedOut, outside, own, blocked, blockedProfile, disabled}, children...)
	w.set(account(offAdmin), say(approver, movie, off))
	for _, who := range []person{own, blocked, blockedProfile, disabled} {
		w.set(account(who), say(approver, movie, allowed))
	}
	w.exec(`UPDATE users SET enabled = false WHERE id = ANY($1)`, []int{disabledAdmin.AccountID, disabled.AccountID})
	w.exec(`UPDATE users SET requests_allowed = false WHERE id = ANY($1)`, []int{blockedAdmin.AccountID, blocked.AccountID})
	w.exec(`UPDATE user_profiles SET requests_blocked = true WHERE id = ANY($1)`, []string{blockedProfile.ProfileID, blockedAdminProfile.ProfileID})

	check := func(why, mediaType string, others ...person) {
		t.Helper()
		want := append(slices.Clone(admins), others...)
		found, err := w.perms.Approvers(t.Context(), w.owner, mediaType)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := w.pool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(t.Context()) }()
		for i, who := range everyone {
			grants, err := w.perms.ResolveGrants(t.Context(), tx, w.owner, who, mediaType)
			if err != nil {
				t.Fatal(err)
			}
			_, holds := grants[approver]
			if listed := slices.Contains(found, who); listed != holds || holds != slices.Contains(want, who) {
				t.Errorf("%s: person %d is listed %v and holds it %v, want %v", why, i, listed, holds, slices.Contains(want, who))
			}
		}
	}
	check("account settings", movie, own)
	check("no settings", series)
	w.set(scope{GroupID: helpers}, say(approver, movie, allowed))
	w.set(account(optedOut), say(approver, movie, off))
	check("a group", movie, own, inGroup)
	w.set(scope{}, say(approver, movie, allowed))
	w.set(scope{GroupID: plain}, say(approver, movie, off))
	check("the server, one group less", movie, own, inGroup)
	w.set(scope{GroupID: plain})
	check("the server", movie, own, inGroup, outside)
	w.server(false, true, 1000)
	check("requests off", movie)
}

// What a person may do is checked again when the request gets going.
func TestSettingChangedWhileWaitingDB(t *testing.T) {
	w := newWorld(t)
	who, admin := w.account("user", 0), w.account("admin", 0)
	w.set(account(who), say(uhd, movie, approval))
	record := w.fresh(movie, uhd)
	record, got := w.commitAs(w.owner, w.act(w.owner, who, kindCreate, record), record)
	if got != "approval" {
		t.Fatalf("4K that needs approval = %q", got)
	}
	w.exec(`UPDATE users SET enabled = false WHERE id = $1`, who.AccountID)
	if got := w.decide(admin, record); got != "no request" {
		t.Fatalf("approving the request of a disabled account = %q", got)
	}
	w.exec(`UPDATE users SET enabled = true WHERE id = $1`, who.AccountID)
	w.set(account(who), say(uhd, movie, off))
	if got := w.decide(admin, record); got != "no "+uhd {
		t.Fatalf("approving 4K the person lost = %q", got)
	}
	// Allowing it is not approving this request.
	w.set(account(who), say(uhd, movie, allowed))
	started := proto.CloneOf(record)
	started.Phase = working
	if _, got := w.commitAs(w.owner, "", started); got != pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_APPROVAL.String() {
		t.Fatalf("starting without the approval = %q", got)
	}
	if got := w.decide(admin, record); got != "allowed" {
		t.Fatalf("approving it = %q", got)
	}

	// Allowed when it was made and in need of approval by the plugin's next
	// commit: back to the approvers, whichever scope says so.
	stricter := map[string]func(){
		"the permission": func() { w.set(account(who), say(uhd, movie, approval)) },
		"the profile":    func() { w.set(profile(who), say(uhd, movie, approval)) },
		"every request":  func() { w.server(true, false, 1000) },
	}
	for name, change := range stricter {
		w.set(account(who), say(uhd, movie, allowed))
		w.set(profile(who))
		w.server(true, true, 1000)
		record := w.fresh(movie, uhd)
		record, got := w.commitAs(w.owner, w.act(w.owner, who, kindCreate, record), record)
		if got != "allowed" {
			t.Fatalf("%s: an allowed request = %q", name, got)
		}
		change()
		started := proto.CloneOf(record)
		started.Phase = working
		if _, got := w.commitAs(w.owner, "", started); got != pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_APPROVAL.String() {
			t.Fatalf("%s: starting it now = %q, want it to need approval", name, got)
		}
		record, got = w.commitAs(w.owner, "", record)
		if got != "approval" {
			t.Fatalf("%s: the next commit left it %q, want it pending", name, got)
		}
		if got := w.decide(admin, record); got != "allowed" {
			t.Fatalf("%s: approving it = %q", name, got)
		}
	}
}

// gate lets one commit get its grants and then holds it there.
type gate struct {
	*permissions.Store
	passed, resume chan struct{}
}

func (g gate) ResolveGrants(ctx context.Context, tx pgx.Tx, owner requestsystem.Owner, who person, mediaType string) (map[string]requestsystem.Grant, error) {
	grants, err := g.Store.ResolveGrants(ctx, tx, owner, who, mediaType)
	g.passed <- struct{}{}
	<-g.resume
	return grants, err
}

// Two servers, one slot left. The second commit starts while the first has
// read its limits and written nothing.
func TestLimitAcrossServersDB(t *testing.T) {
	w := newWorld(t)
	w.server(true, true, 1)
	held := limited(say(uhd, movie, allowed), 1, 7)
	for _, tc := range []struct {
		name, limit   string
		first, second *pluginv1.RequestRecord
	}{
		{"one permission", uhd, w.fresh(movie, uhd), w.fresh(movie, uhd)},
		{"movies and series together", "request", w.fresh(movie), w.fresh(series)},
	} {
		who := w.account("user", 0)
		w.set(account(who), held)
		if tc.limit == uhd {
			w.exec(`INSERT INTO request_user_limits (user_id, limit_mode) VALUES ($1, 'unlimited')`, who.AccountID)
		}
		g := gate{w.perms, make(chan struct{}, 2), make(chan struct{})}
		got := make([]string, 2)
		var both sync.WaitGroup
		commit := func(i int, record *pluginv1.RequestRecord) {
			token := w.act(w.owner, who, kindCreate, record)
			pool, cipher := connect(t)
			server := requestsystem.NewStore(pool, cipher, g)
			both.Go(func() {
				response, err := server.Commit(t.Context(), w.owner, &pluginv1.CommitRequestRecordsRequest{ActToken: token, Writes: write(record)})
				got[i] = verdict(t, response, err)
			})
		}
		commit(0, tc.first)
		<-g.passed
		commit(1, tc.second)
		w.blocked(g.passed)
		close(g.resume)
		both.Wait()
		slices.Sort(got)
		if want := []string{"allowed", "limit " + tc.limit}; !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", tc.name, got, want)
		}
	}
}

// blocked waits until a commit waits for the account's lock or, without one,
// has got past it.
func (w *world) blocked(passed <-chan struct{}) {
	w.t.Helper()
	timeout := time.After(20 * time.Second)
	for {
		var waits bool
		if err := w.pool.QueryRow(w.t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%pg_advisory_xact_lock%')`).Scan(&waits); err != nil {
			w.t.Fatal(err)
		}
		if waits {
			return
		}
		select {
		case <-passed:
			return
		case <-timeout:
			w.t.Fatal("the second commit neither waited nor went on")
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// What a person is shown is what the next commits do.
func TestEffectiveMatchesCommitDB(t *testing.T) {
	w := newWorld(t)
	w.server(true, true, 6)
	parent := w.account("user", 0)
	child := w.profile(parent.AccountID, false)
	w.set(account(parent), limited(say(uhd, movie, allowed), 3, 30), say(uhd, series, off), say(dub, series, approval))
	w.set(profile(child), limited(say(uhd, movie, inherit), 2, 30))
	w.want("allowed", child, series)
	w.want("allowed", child, movie, uhd)

	left := func(who person, mediaType, permission string) (permissions.Level, int) {
		t.Helper()
		held, err := w.perms.Effective(t.Context(), w.owner, who)
		if err != nil {
			t.Fatal(err)
		}
		for _, grant := range permissions.ViewerGrants(held, mediaType) {
			if grant.GetKey() != permission {
				continue
			}
			at := slices.IndexFunc(held, func(h permissions.Held) bool { return h.Permission == permission && h.MediaType == mediaType })
			if grant.Remaining == nil {
				return held[at].Level, -1
			}
			return held[at].Level, int(grant.GetRemaining())
		}
		return off, 0
	}
	check := func(who person, mediaType, permission string, level permissions.Level, remaining int) {
		t.Helper()
		if gotLevel, got := left(who, mediaType, permission); gotLevel != level || got != remaining {
			t.Fatalf("%s for a %s is shown as %s with %d left, want %s with %d", permission, mediaType, gotLevel, got, level, remaining)
		}
	}
	check(parent, series, uhd, off, 0)
	check(parent, series, dub, approval, -1)
	check(parent, series, "request", allowed, 4)
	check(parent, movie, uhd, allowed, 2)
	check(child, movie, uhd, allowed, 1)
	w.want("allowed", child, movie, uhd)
	check(child, movie, uhd, allowed, 0)
	w.want("limit "+uhd, child, movie, uhd)
	check(parent, movie, uhd, allowed, 1)
	w.want("allowed", parent, movie, uhd)
	w.want("limit "+uhd, parent, movie, uhd)
	check(child, movie, "request", allowed, 2)
	w.want("allowed", child, series)
	w.want("allowed", parent, movie)
	check(parent, series, "request", allowed, 0)
	w.want("limit request", parent, series)
	if used, err := w.perms.RequestsUsed(t.Context(), w.owner, parent.AccountID, 7); err != nil || used != 6 {
		t.Fatalf("the account used %d, %v; want all 6", used, err)
	}

	// Limits lowered below what was used leave nothing, and never less.
	w.server(true, true, 2)
	w.set(account(parent), limited(say(uhd, movie, allowed), 1, 30), limited(say(dub, series, allowed), 0, 30))
	for _, who := range []person{parent, child} {
		check(who, movie, "request", allowed, 0)
		check(who, series, "request", allowed, 0)
		check(who, movie, uhd, allowed, 0)
		check(who, series, dub, allowed, 0)
		w.want("limit request", who, series)
	}
	w.server(true, true, 1000)
	w.want("limit "+uhd, parent, movie, uhd)
	w.want("limit "+dub, parent, series, dub)
	// Raised by one over what was used, there is one.
	w.set(account(parent), limited(say(uhd, movie, allowed), 4, 30))
	check(parent, movie, uhd, allowed, 1)
	w.want("allowed", parent, movie, uhd)
	w.want("limit "+uhd, parent, movie, uhd)
}

// Declaring grants nothing, and settings follow the key: a shared one through
// a change of plugin, a plugin's own through its removal and return.
func TestDeclarationsGrantNothingDB(t *testing.T) {
	w := newWorld(t)
	who := w.account("user", 0)
	accept := func(revision int64) error {
		_, err := w.perms.AcceptSuggestions(t.Context(), w.owner, revision)
		return err
	}
	catalog := func() *permissions.Catalog {
		t.Helper()
		out, err := w.perms.Catalog(t.Context(), w.owner)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	// Suggestions wait for an administrator, who accepts what was shown and
	// keeps what was decided before.
	w.want("no "+dub, who, movie, dub)
	w.set(scope{}, say(uhd, movie, off))
	shown := catalog().Revision
	w.observe(w.owner, declare(uhd), declare(dub), declare("extra"), declare(approver), declare("request"))
	if err := accept(shown); !errors.Is(err, requests.ErrStaleRevision) {
		t.Fatalf("accepting a permission that was not shown = %v", err)
	}
	if err := accept(catalog().Revision); err != nil {
		t.Fatal(err)
	}
	w.want("allowed", who, movie, dub, "extra")
	w.want("no "+uhd, who, movie, uhd)
	w.want("allowed", who, series, uhd)
	// Silo's own keys take nothing from a declaration.
	if held, err := w.perms.Effective(t.Context(), w.owner, who); err != nil || slices.ContainsFunc(held, func(h permissions.Held) bool { return h.Permission == approver }) {
		t.Fatalf("a declared request.approve was granted: %+v, %v", held, err)
	}
	w.server(true, false, 1000)
	w.want("approval", who, movie)
	w.server(true, true, 1000)

	// Added later: off, and the suggestions are not accepted again.
	w.observe(w.owner, declare(uhd), declare(dub), declare("extra"), declare("later"))
	w.want("no later", who, movie, "later")
	if err := accept(permissions.AnyRevision); !errors.Is(err, permissions.ErrAlreadyAccepted) {
		t.Fatalf("accepting twice = %v", err)
	}
	// Another name is the same permission. Another key, or a media type that
	// comes later, is new.
	renamed := declare(dub, movie)
	renamed.Name = "Dubbed"
	w.observe(w.owner, renamed, declare("extra2"))
	w.want("allowed", who, movie, dub)
	w.want("no "+dub, who, series, dub) // the media type is gone
	w.want("no extra", who, movie, "extra")
	w.want("no extra2", who, movie, "extra2")
	w.want("no "+uhd, who, series, uhd)
	w.observe(w.owner, declare(dub), declare("extra"))
	w.want("allowed", who, series, dub, "extra")

	// Uninstalled, and another request system takes over.
	w.exec(`DELETE FROM plugin_installations WHERE plugin_id = $1`, w.owner.PluginID)
	first := w.owner
	w.owner = requestsystem.Owner{PluginID: "test." + uuid.NewString(), CapabilityID: "requests"}
	w.want("no "+dub, who, movie, dub)
	w.observe(w.owner, declare(uhd), declare(dub))
	w.want("no "+dub, who, movie, dub)
	w.want("no "+uhd, who, movie, uhd)
	w.want("allowed", who, series, uhd)
	w.set(scope{}, say(uhd, movie, allowed), say(uhd, series, off))
	w.owner = first
	w.observe(w.owner, declare(uhd), declare(dub))
	w.want("allowed", who, movie, dub, uhd)
	w.want("no "+uhd, who, series, uhd)

	// A key that only looks shared never gets as far as the catalog.
	before := catalog().Revision
	if err := w.describe(w.owner, []string{movie}, declare("request.8k")); err == nil || catalog().Revision != before {
		t.Fatalf("declaring a reserved key = %v", err)
	}
}

// A save applies to what the administrator or household manager was looking
// at, and only to settings the scope can have.
func TestReplaceSettingsDB(t *testing.T) {
	w := newWorld(t)
	parent := w.account("user", 0)
	child := w.profile(parent.AccountID, false)
	replace := func(where scope, revision int64, by auth.ActingProfile, settings ...setting) (*permissions.Settings, error) {
		return w.perms.ReplaceSettings(t.Context(), w.owner, where, settings, revision, by)
	}

	// Two saves of a scope nobody saved before.
	var both sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		both.Go(func() { _, errs[i] = replace(account(parent), 0, auth.ActingProfile{}, say(uhd, movie, off)) })
	}
	both.Wait()
	if (errs[0] == nil) == (errs[1] == nil) || !errors.Is(errors.Join(errs...), requests.ErrStaleRevision) {
		t.Fatalf("two first saves = %v; want one of them stale", errs)
	}

	var manager auth.ActingProfile
	manager.ID = parent.ProfileID
	if err := w.pool.QueryRow(t.Context(), `SELECT pin_revision FROM user_profiles WHERE id = $1`, parent.ProfileID).Scan(&manager.PINRevision); err != nil {
		t.Fatal(err)
	}
	saved, err := replace(profile(child), 0, manager, say(uhd, movie, off))
	if err != nil || saved.Revision == 0 {
		t.Fatalf("a household manager's save = %+v, %v", saved, err)
	}
	for _, by := range []auth.ActingProfile{{ID: parent.ProfileID, PINRevision: manager.PINRevision + 1}, {ID: child.ProfileID, PINRevision: manager.PINRevision}} {
		if _, err := replace(profile(child), saved.Revision, by); !errors.Is(err, auth.ErrActingProfileChanged) {
			t.Fatalf("a save by a manager who no longer is one = %v", err)
		}
	}
	other := w.account("user", 0)
	if _, err := replace(scope{AccountID: other.AccountID, ProfileID: child.ProfileID}, 0, auth.ActingProfile{}); !errors.Is(err, requests.ErrNotFound) {
		t.Fatalf("a profile of another account = %v", err)
	}

	// Another plugin's settings are not part of the save.
	w.set(account(parent), say(dub, movie, allowed))
	second := w.owner
	second.PluginID += ".other"
	w.observe(second, declare(dub))
	if _, err := w.perms.ReplaceSettings(t.Context(), second, account(parent), nil, permissions.AnyRevision, auth.ActingProfile{}); err != nil {
		t.Fatal(err)
	}
	w.want("allowed", parent, movie, dub)

	for name, tc := range map[string]struct {
		where scope
		one   setting
		field string
	}{
		"not declared":             {account(parent), say("nothing", movie, allowed), "permission"},
		"server inherits":          {scope{}, say(uhd, movie, inherit), "level"},
		"profile widens the level": {profile(child), say(uhd, movie, allowed), "level"},
		"profile approves":         {profile(child), say(approver, movie, off), "permission"},
		"approve after approval":   {account(parent), say(approver, movie, approval), "level"},
		"approve with a limit":     {account(parent), limited(say(approver, movie, allowed), 1, 1), "limit_mode"},
		"window too long":          {account(parent), limited(say(uhd, movie, allowed), 1, permissions.MaxWindowDays+1), "window_days"},
		"limit without a number":   {account(parent), setting{Permission: uhd, MediaType: movie, Level: allowed, LimitMode: requests.LimitModeCustom, WindowDays: new(7)}, "max_requests"},
		"number without a limit":   {account(parent), setting{Permission: uhd, MediaType: movie, Level: allowed, LimitMode: requests.LimitModeInherit, MaxRequests: new(7)}, "max_requests"},
	} {
		_, err := replace(tc.where, permissions.AnyRevision, auth.ActingProfile{}, tc.one)
		invalid, ok := errors.AsType[*requests.ValidationError](err)
		if !ok || invalid.FieldErrors["settings[0]."+tc.field] == "" {
			t.Errorf("%s: %v, want %s refused", name, err, tc.field)
		}
	}
}
