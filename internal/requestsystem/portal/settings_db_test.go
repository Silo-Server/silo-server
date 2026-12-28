package portal_test

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/pluginhost"
	"github.com/Silo-Server/silo-server/internal/plugins"
	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
	"github.com/Silo-Server/silo-server/internal/requestsystem/manual"
	"github.com/Silo-Server/silo-server/internal/requestsystem/portal"
)

type rpc = pluginv1.RequestSystemClient

// shop is an installed request plugin and the database that knows of it.
type shop struct {
	importFrom string
	rpc
	t        *testing.T
	pool     *pgxpool.Pool
	owner    requestsystem.Owner
	install  int
	says     *pluginv1.DescribeRequestSystemResponse
	err      error
	asked    func() // runs while the plugin is asked
	declared []string
	refuses  error // to record what it declares
	running  bool  // on this server
	settings int   // times it got its settings here
	setErr   error
}

func (s *shop) Describe(context.Context, *pluginv1.DescribeRequestSystemRequest, ...grpc.CallOption) (*pluginv1.DescribeRequestSystemResponse, error) {
	if s.asked != nil {
		s.asked()
	}
	return s.says, s.err
}

func (s *shop) RequestSystems(ctx context.Context) ([]plugins.RequestSystem, error) {
	var enabled bool
	if err := s.pool.QueryRow(ctx, `SELECT enabled FROM plugin_installations WHERE id = $1`, s.install).Scan(&enabled); err != nil || !enabled {
		return nil, err
	}
	return []plugins.RequestSystem{{InstallationID: s.install, PluginID: s.owner.PluginID, CapabilityID: s.owner.CapabilityID, DisplayName: "Shop", UsesRequesterEmail: true, ImportFromRouter: s.importFrom}}, nil
}

func (s *shop) RequestSystemClient(_ context.Context, pluginID, capabilityID string) (*pluginhost.RequestSystemClient, error) {
	if (requestsystem.Owner{PluginID: pluginID, CapabilityID: capabilityID}) != s.owner {
		return nil, plugins.ErrRequestSystemUnavailable
	}
	return pluginhost.NewRequestSystemClient(s, nil, s, capabilityID), nil
}

func (s *shop) SendSettings(_ context.Context, installation int) (bool, error) {
	if installation != s.install {
		return false, plugins.ErrInstallationNotFound
	}
	if !s.running || s.setErr != nil {
		return false, s.setErr
	}
	s.settings++
	return true, nil
}

func (s *shop) exec(query string, args ...any) {
	s.t.Helper()
	if _, err := s.pool.Exec(context.WithoutCancel(s.t.Context()), query, args...); err != nil {
		s.t.Fatal(err)
	}
}

func newShop(t *testing.T) (*shop, *portal.Manager) {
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
	s := &shop{t: t, pool: pool, owner: requestsystem.Owner{PluginID: "test." + uuid.NewString(), CapabilityID: "requests"},
		says: &pluginv1.DescribeRequestSystemResponse{MediaTypes: []string{"movie"}, Ready: true}}
	if err := pool.QueryRow(t.Context(), `INSERT INTO plugin_installations (plugin_id, version, install_path) VALUES ($1, '1.0.0', '/x') RETURNING id`,
		s.owner.PluginID).Scan(&s.install); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.exec(`DELETE FROM plugin_installations WHERE id = $1`, s.install)
		s.exec(`UPDATE request_system_settings SET plugin_id = DEFAULT, capability_id = DEFAULT, share_requester_email = false, ready = DEFAULT, problem = '', media_types = DEFAULT`)
	})
	return s, portal.NewManager(pool, s, mediarequests.NewRepository(pool, nil), func(_ context.Context, _ pgx.Tx, _ requestsystem.Owner, description *pluginv1.DescribeRequestSystemResponse) error {
		if s.refuses != nil {
			return s.refuses
		}
		s.declared = nil
		for _, permission := range description.GetPermissions() {
			s.declared = append(s.declared, permission.GetKey())
		}
		return nil
	}, manual.New(pluginhost.RequestServices{}, pool))
}

// A plugin becomes active only after it answered, one administrator's change
// does not undo another's, and an active plugin that goes away stays active
// without taking requests.
func TestChoosingARequestSystemDB(t *testing.T) {
	s, m := newShop(t)
	ctx := t.Context()
	before, err := m.Settings(ctx)
	if err != nil || before.Active == nil || *before.Active != manual.Owner {
		t.Fatalf("an untouched server has %+v, %v", before, err)
	}
	if system, err := m.Active(ctx); system == nil || system.Owner != manual.Owner || !system.Ready || system.ShareEmail || err != nil {
		t.Fatalf("the manual plugin reads as %+v, %v", system, err)
	}

	local, err := m.Plugin(ctx, manual.Owner)
	if _, ok := local.(*manual.Plugin); err != nil || !ok {
		t.Fatalf("manual requests need an external installation: %T %v", local, err)
	}
	s.err = errors.New("it crashed")
	if _, err := m.Update(ctx, &s.owner, false, before.Revision); !errors.Is(err, portal.ErrUnavailable) {
		t.Fatalf("choosing a plugin that does not answer: %v", err)
	}
	s.err = nil
	if _, err := m.Update(ctx, &requestsystem.Owner{PluginID: "missing", CapabilityID: "requests"}, false, before.Revision); !errors.Is(err, portal.ErrUnavailable) {
		t.Fatalf("choosing a plugin that is not there: %v", err)
	}
	chosen, err := m.Update(ctx, &s.owner, false, before.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Update(ctx, nil, false, before.Revision); !errors.Is(err, portal.ErrStaleSettings) {
		t.Fatalf("a change made against old settings: %v", err)
	}
	system, err := m.Active(ctx)
	if err != nil || system == nil || system.Owner != s.owner || system.Name != "Shop" || !system.Ready || !slices.Equal(system.MediaTypes, []string{"movie"}) {
		t.Fatalf("active = %+v, %v", system, err)
	}
	if system.ShareEmail {
		t.Fatal("the plugin gets email addresses nobody allowed it")
	}
	if _, err := m.Update(ctx, &s.owner, true, chosen.Revision); err != nil {
		t.Fatal(err)
	}
	if system, err = m.Active(ctx); err != nil || !system.ShareEmail {
		t.Fatalf("active = %+v, %v; want email addresses shared", system, err)
	}

	s.exec(`UPDATE plugin_installations SET enabled = false WHERE id = $1`, s.install)
	if system, err = m.Active(ctx); err != nil || system == nil || system.Owner != s.owner || system.Ready || system.Problem == "" {
		t.Fatalf("a plugin that is turned off = %+v, %v; want it active and not ready", system, err)
	}
	// Back to manual requests while the plugin is broken.
	s.err = errors.New("it crashed")
	if _, err := m.Update(ctx, nil, true, -1); err != nil {
		t.Fatal(err)
	}
	if system, err := m.Active(ctx); system == nil || system.Owner != manual.Owner || !system.Ready || system.ShareEmail || err != nil {
		t.Fatalf("active = %+v, %v; want manual", system, err)
	}
}

// A ready plugin can take over from manual requests, unless an administrator
// chose a system or configured a server for the built-in one.
func TestInstalledRequestSystemStartsDB(t *testing.T) {
	s, m := newShop(t)
	ctx := t.Context()
	untouched := func() {
		s.exec(`UPDATE request_system_settings SET plugin_id = DEFAULT, capability_id = DEFAULT, ready = DEFAULT, media_types = DEFAULT, revision = 1`)
	}
	untouched()
	t.Cleanup(untouched)
	active := func(when string, want bool) {
		t.Helper()
		if err := m.UseInstalled(ctx); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		if system, err := m.Active(ctx); err != nil || system == nil || (system.Owner == s.owner) != want {
			t.Fatalf("%s: active = %+v, %v; want a plugin: %v", when, system, err, want)
		}
	}
	s.exec(`UPDATE plugin_installations SET enabled = false WHERE id = $1`, s.install)
	active("no plugin", false)
	s.exec(`UPDATE plugin_installations SET enabled = true WHERE id = $1`, s.install)

	s.asked = func() {
		s.exec(`INSERT INTO request_integrations (id, name, base_url, capability_id) VALUES ('used', 'Provider', 'https://provider.example', 'router')`)
	}
	t.Cleanup(func() { s.exec(`DELETE FROM request_integrations WHERE id = 'used'`) })
	active("a server was added while the plugin was answering", false)
	s.asked = nil
	active("the server has saved connections", false)
	s.exec(`DELETE FROM request_integrations WHERE id = 'used'`)

	s.says.Ready, s.says.Problem = false, "Set up a server."
	active("a plugin still needs setup", false)
	s.says.Ready, s.says.Problem = true, ""
	// A plugin's own setup page can write its settings without changing its installation.
	if err := plugins.NewRuntimeConfigStore(s.pool).PutGlobalConfig(ctx, s.install, "server", map[string]any{"configured": true}); err != nil {
		t.Fatal(err)
	}
	// A request can arrive while the external plugin is answering Describe.
	// A switch now would hide the request until someone switched back.
	name := uuid.NewString()
	s.exec(`INSERT INTO users (username,email,password_hash,role) VALUES ($1::text,$1::text||'@example.test','x','user')`, name)
	t.Cleanup(func() { s.exec(`DELETE FROM users WHERE username=$1::text`, name) })
	s.exec(`INSERT INTO user_profiles (id,user_id,name,is_primary) SELECT $1::text,id,'Home',true FROM users WHERE username=$1::text`, name)
	s.asked = func() {
		s.exec(`INSERT INTO request_system_records
			(id,plugin_id,capability_id,user_id,profile_id,media_type,external_ids,title_keys,name,year,seasons,permissions,
			approval,approved_permissions,phase,label,detail,reason,content,unique_keys,data)
			SELECT $1::text,'silo.requests.manual','requests',id,$1::text,'movie','{"tmdb":"1"}','{movie:tmdb:1}','Film',0,'{}','{request}',
				'pending','{}','waiting','','','','{}','{movie:tmdb:1}','' FROM users WHERE username=$1::text`, name)
	}
	active("request made while asking the plugin", false)
	s.asked = func() { t.Fatal("asked a plugin to replace an open manual queue") }
	active("pending manual request", false)
	s.asked = nil
	s.exec(`UPDATE request_system_records SET phase='ended' WHERE id=$1::text`, name)
	active("the plugin saved its settings and manual requests are closed", true)
	if _, err := m.Update(ctx, nil, false, -1); err != nil {
		t.Fatal(err)
	}
	active("an administrator went back to manual requests", false)
}

// A plugin that was set up, updated or turned back on is asked again, also
// when that happened while it was being asked.
func TestChangedPluginSettingsAreNoticedDB(t *testing.T) {
	s, m := newShop(t)
	ctx := t.Context()
	want := func(when string, changed bool) {
		t.Helper()
		if got, err := m.Changed(ctx); err != nil || got != changed {
			t.Fatalf("%s: changed = %v, %v", when, got, err)
		}
	}
	save := func() {
		s.exec(`INSERT INTO plugin_runtime_configs (plugin_installation_id, config_key, config_value) VALUES ($1, 'server', '{}')
			ON CONFLICT (plugin_installation_id, config_key) DO UPDATE SET updated_at = clock_timestamp()`, s.install)
	}
	want("no plugin is active", false)
	s.says = &pluginv1.DescribeRequestSystemResponse{MediaTypes: []string{"movie"}, Problem: "Add a server."}
	if _, err := m.Update(ctx, &s.owner, false, -1); err != nil {
		t.Fatal(err)
	}
	want("just chosen", false)

	save()
	want("a server was added", true)
	s.says = &pluginv1.DescribeRequestSystemResponse{MediaTypes: []string{"movie", "series"}, Ready: true,
		Permissions: []*pluginv1.RequestPermission{{Key: "request.4k", Name: "4K", MediaTypes: []string{"movie"}}}}
	s.asked = save
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	system, err := m.Active(ctx)
	if err != nil || !system.Ready || system.Problem != "" || !slices.Equal(system.MediaTypes, []string{"movie", "series"}) || !slices.Equal(s.declared, []string{"request.4k"}) {
		t.Fatalf("active = %+v, %v, declared %q", system, err, s.declared)
	}
	want("another server was added meanwhile", true)
	s.asked = nil
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	want("asked since", false)

	s.err = errors.New("it is restarting")
	if err := m.Refresh(ctx); !errors.Is(err, portal.ErrUnavailable) {
		t.Fatalf("refresh = %v", err)
	}
	if system, err := m.Active(ctx); err != nil || !system.Ready {
		t.Fatalf("a restart turned requests off: %+v, %v", system, err)
	}
	s.exec(`UPDATE plugin_installations SET version = '1.1.0', updated_at = clock_timestamp() WHERE id = $1`, s.install)
	want("it was updated", true)
	s.exec(`UPDATE plugin_installations SET enabled = false WHERE id = $1`, s.install)
	want("it is turned off", false)
}

// The plugin on this server gets settings another server saved, once, and
// before it is asked what it offers.
func TestSettingsOfAnotherServerReachThePluginDB(t *testing.T) {
	s, m := newShop(t)
	ctx := t.Context()
	look := func(when string, sent int) {
		t.Helper()
		if _, err := m.Changed(ctx); err != nil || s.settings != sent {
			t.Fatalf("%s: the plugin got its settings %d times, %v; want %d", when, s.settings, err, sent)
		}
	}
	save := func() {
		s.exec(`INSERT INTO plugin_runtime_configs (plugin_installation_id, config_key, config_value) VALUES ($1, 'server', '{}')
			ON CONFLICT (plugin_installation_id, config_key) DO UPDATE SET updated_at = clock_timestamp()`, s.install)
	}
	s.running = true
	save()
	look("another system is active", 0)
	if _, err := m.Update(ctx, &s.owner, false, -1); err != nil {
		t.Fatal(err)
	}
	s.running = false
	look("it is not running here", 0)
	s.running = true
	look("it runs", 1)
	look("nothing changed", 1)
	save()
	s.setErr = errors.New("it did not answer")
	if _, err := m.Changed(ctx); !errors.Is(err, portal.ErrUnavailable) {
		t.Fatalf("a plugin that did not take its settings: %v", err)
	}
	s.setErr = nil
	look("it answers again", 2)
	look("nothing changed since", 2)

	save()
	s.asked = func() {
		if s.settings != 3 {
			t.Errorf("the plugin was asked with its settings sent %d times, want 3", s.settings)
		}
	}
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
}

// Of two servers that ask the plugin at once, the one that asked last is
// right, whichever answer arrives first.
func TestLaterDescriptionStandsDB(t *testing.T) {
	s, m := newShop(t)
	ctx := t.Context()
	if _, err := m.Update(ctx, &s.owner, false, -1); err != nil {
		t.Fatal(err)
	}
	slow, now := s.says, &pluginv1.DescribeRequestSystemResponse{MediaTypes: []string{"movie", "series"}, Ready: true,
		Permissions: []*pluginv1.RequestPermission{{Key: "request.4k", Name: "4K", MediaTypes: []string{"movie"}}}}
	s.asked = func() {
		s.asked, s.says = nil, now
		if err := m.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
		s.says = slow
	}
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	system, err := m.Active(ctx)
	if err != nil || !slices.Equal(system.MediaTypes, now.MediaTypes) || !slices.Equal(s.declared, []string{"request.4k"}) {
		t.Fatalf("active = %+v, %v, declared %q; want the later answer", system, err, s.declared)
	}

	// What the plugin offers and the permissions it declares change together,
	// or not at all.
	s.says = &pluginv1.DescribeRequestSystemResponse{MediaTypes: []string{"movie"}, Problem: "Add a server."}
	if _, err := m.Update(ctx, &s.owner, false, 0); !errors.Is(err, portal.ErrStaleSettings) || !slices.Equal(s.declared, []string{"request.4k"}) {
		t.Errorf("a refused change = %v, declared %q; want the permissions left alone", err, s.declared)
	}
	s.refuses = errors.New("no")
	_, updated := m.Update(ctx, &s.owner, false, -1)
	refreshed := m.Refresh(ctx)
	system, err = m.Active(ctx)
	if err != nil || !errors.Is(updated, s.refuses) || !errors.Is(refreshed, s.refuses) || !system.Ready || !slices.Equal(system.MediaTypes, now.MediaTypes) {
		t.Errorf("active = %+v, %v after %v and %v; want the description that goes with the permissions", system, err, updated, refreshed)
	}
}

// People are named as the household knows them, and only existing ones are.
func TestAccountsDB(t *testing.T) {
	s, _ := newShop(t)
	ctx := t.Context()
	name := "user-" + uuid.NewString()
	var account int
	if err := s.pool.QueryRow(ctx, `INSERT INTO users (username, email, password_hash, role) VALUES ($1, $2, 'x', 'user') RETURNING id`, name, name+"@example.test").Scan(&account); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.exec(`DELETE FROM users WHERE id = $1`, account) })
	parent, child := requestsystem.Person{AccountID: account, ProfileID: uuid.NewString()}, requestsystem.Person{AccountID: account, ProfileID: uuid.NewString()}
	s.exec(`INSERT INTO user_profiles (id, user_id, name, is_primary) VALUES ($1, $3, 'Home', true), ($2, $3, 'Sam', false)`, parent.ProfileID, child.ProfileID, account)
	people := portal.NewAccounts(s.pool)

	who, err := people.Identity(ctx, parent)
	if err != nil || who.GetDisplayName() != name || who.GetEmail() != name+"@example.test" || !who.GetPrimaryProfile() || len(who.GetGroupIds()) != 0 {
		t.Fatalf("the main profile = %+v, %v", who, err)
	}
	if who, err = people.Identity(ctx, child); err != nil || who.GetDisplayName() != "Sam" || who.GetPrimaryProfile() {
		t.Fatalf("the child = %+v, %v", who, err)
	}
	if _, err := people.Identity(ctx, requestsystem.Person{AccountID: account + 1, ProfileID: child.ProfileID}); !errors.Is(err, requestsystem.ErrPersonNotFound) {
		t.Fatalf("a profile of another account: %v", err)
	}
	gone := requestsystem.Person{AccountID: account, ProfileID: "gone"}
	names, err := people.Names(ctx, []requestsystem.Person{parent, child, gone, child})
	if err != nil || len(names) != 2 || names[parent] != name || names[child] != "Sam ("+name+")" {
		t.Fatalf("names = %v, %v", names, err)
	}
}

func (s *shop) PlanImport(_ context.Context, req *pluginv1.PlanRequestImportRequest, _ ...grpc.CallOption) (*pluginv1.PlanRequestImportResponse, error) {
	if len(req.Connections) != 1 || req.Connections[0].Id != "chosen" {
		s.t.Fatal("the planner must only see its own enabled connection")
	}
	return &pluginv1.PlanRequestImportResponse{Connections: []*pluginv1.ImportedConnection{{ConnectionId: "chosen", Key: "main"}}}, nil
}

// Only the plugin calls are faked. Use the real transaction for an edit made
// while the plugin is checking settings and for the administrator's retry.
func (s *shop) ImportRequestConfig(ctx context.Context, target plugins.RequestSystem, entries map[string]map[string]any, check func(*pluginhost.RequestSystemClient) error, save func(pgx.Tx) error) error {
	if entries["main"]["url"] != "https://provider.example" {
		s.t.Fatal("lost the connection address")
	}
	if err := check(pluginhost.NewRequestSystemClient(s, nil, s, target.CapabilityID)); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, save)
}

func TestRequestImportRechecksSourceAndSelectionDB(t *testing.T) {
	s, m := newShop(t)
	ctx := t.Context()
	s.importFrom = "router"
	before, err := m.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s.exec(`INSERT INTO request_integrations (id,name,enabled,base_url,capability_id,installation_id) VALUES
 ('chosen','First',true,'https://provider.example','router',$1),
 ('disabled','Second',false,'https://other.example','router',$1),
 ('foreign','Other',true,'https://other.example','different',$1)`, s.install)
	t.Cleanup(func() { s.exec(`DELETE FROM request_integrations WHERE installation_id=$1`, s.install) })
	offered, err := m.Available(ctx)
	if err != nil || len(offered) != 2 || !offered[1].CanImport || !offered[0].Active || offered[0].CanImport || offered[0].PluginID != manual.Owner.PluginID {
		t.Fatalf("import unavailable: %v", err)
	}
	s.exec(`INSERT INTO plugin_provision_ownership (plugin_installation_id,config_fields) VALUES ($1,'{"main":["url"]}')`, s.install)
	if offered, err = m.Available(ctx); err != nil || len(offered) != 2 || offered[1].CanImport {
		t.Fatalf("import offered for provisioned settings: %v", err)
	}
	s.exec(`DELETE FROM plugin_provision_ownership WHERE plugin_installation_id=$1`, s.install)
	s.asked = func() { s.exec(`UPDATE request_integrations SET name='Changed' WHERE id='chosen'`) }
	if _, err = m.ImportAndChoose(ctx, s.owner, false, before.Revision); !errors.Is(err, portal.ErrStaleSettings) {
		t.Fatalf("import saved a stale source: %v", err)
	}
	s.asked = nil
	if _, err = m.ImportAndChoose(ctx, s.owner, false, before.Revision+1); !errors.Is(err, portal.ErrStaleSettings) {
		t.Fatalf("import accepted a different selection revision: %v", err)
	}
	got, err := m.ImportAndChoose(ctx, s.owner, false, before.Revision)
	if err != nil || got.Active == nil || *got.Active != s.owner || got.ShareEmail || got.Revision != before.Revision+1 {
		t.Fatalf("retry: %+v, %v", got, err)
	}
}
