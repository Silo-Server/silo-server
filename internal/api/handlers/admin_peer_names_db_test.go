package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// statementCounter counts the statements a pool sends: each single query, and
// each statement queued in a batch.
type statementCounter struct {
	mu sync.Mutex
	n  int
}

func (c *statementCounter) add() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n++
}

func (c *statementCounter) reset() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := c.n
	c.n = 0
	return n
}

func (c *statementCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.add()
	return ctx
}

func (*statementCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (*statementCounter) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return ctx
}

func (c *statementCounter) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {
	c.add()
}

func (*statementCounter) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

// newCountedPools opens two pools on the test database: setup for seeding, and
// traced, whose every statement the returned counter counts. It skips the test
// when no database is set.
func newCountedPools(t *testing.T) (setup, traced *pgxpool.Pool, counter *statementCounter) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	setup, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(setup.Close)
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	counter = &statementCounter{}
	config.ConnConfig.Tracer = counter
	traced, err = pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	return setup, traced, counter
}

// TestAdminPeerNamesQueryCountDB: the peer list's name read sends the same
// number of statements for one account as for several, and names each account
// as ReadAdminUserDevices and the account's own username do. The device list,
// which reads every account, sends no more than one statement over that and
// gives each account the devices ReadAdminUserDevices does. Three accounts: two
// with inventory rows, one without; a fourth ID names no account.
func TestAdminPeerNamesQueryCountDB(t *testing.T) {
	ctx := t.Context()
	setup, traced, counter := newCountedPools(t)

	unique := fmt.Sprintf("peer-names-%d", time.Now().UnixNano())
	usernames := map[string]string{}
	var ids [3]int
	for i, label := range []string{"alice", "bob", "carol"} {
		usernames[label] = unique + "-" + label
		if err := setup.QueryRow(ctx, `INSERT INTO users(username, role) VALUES ($1, 'user') RETURNING id`, usernames[label]).Scan(&ids[i]); err != nil {
			t.Fatal(err)
		}
		id := ids[i]
		t.Cleanup(func() { _, _ = setup.Exec(context.WithoutCancel(ctx), `DELETE FROM users WHERE id = $1`, id) })
	}
	alice, bob, carol := ids[0], ids[1], ids[2]
	provider := pgstore.NewPostgresProvider(setup)
	seed := func(user int, profileID, profileName string, devices []userstore.DeviceEntry, settingsOnly ...userstore.DeviceSettingEntry) {
		t.Helper()
		store, err := provider.ForUser(ctx, user)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.CreateProfile(ctx, userstore.Profile{ID: profileID, Name: profileName}); err != nil {
			t.Fatal(err)
		}
		registry := store.(userstore.DeviceRegistry)
		for _, device := range devices {
			device.ProfileID = profileID
			if err := registry.RegisterDevice(ctx, device); err != nil {
				t.Fatal(err)
			}
		}
		for _, entry := range settingsOnly {
			entry.ProfileID = profileID
			if err := store.SetDeviceSetting(ctx, entry); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Alice has one registered device and one known only from saved settings;
	// Bob has one registered device; Carol has no profile and no device.
	seed(alice, "profile-alice", " Alice ",
		[]userstore.DeviceEntry{{DeviceID: "living-room", DeviceName: "Living Room TV", DevicePlatform: "tvOS", ClientVersion: "1.3.0", ClientBuild: "31"}},
		userstore.DeviceSettingEntry{DeviceID: "pixel", DeviceName: "Pixel", DevicePlatform: "android", Key: "playback.quality", Value: "high"})
	seed(bob, "profile-bob", "Bob",
		[]userstore.DeviceEntry{{DeviceID: "tablet", DeviceName: "Tablet", DevicePlatform: "android"}})

	// Bob's tablet has one device-level value, which counts as an override; his
	// profile's own value of the same setting does not.
	bobStore, err := provider.ForUser(ctx, bob)
	if err != nil {
		t.Fatal(err)
	}
	for _, identity := range []userstore.SettingIdentity{
		{Key: "playback.auto_play_next", Scope: settingscontract.ScopeProfile, ProfileID: "profile-bob"},
		{Key: "playback.auto_play_next", Scope: settingscontract.ScopeProfileDevice, ProfileID: "profile-bob", DeviceID: "tablet"},
	} {
		if _, err := bobStore.UpsertSettingValue(ctx, identity, json.RawMessage("false")); err != nil {
			t.Fatal(err)
		}
	}

	h := &AdminHandler{userRepo: auth.NewUserRepository(traced), pool: traced, storeProv: pgstore.NewPostgresProvider(traced)}
	const missing = 2_000_000_000
	all := []int{alice, bob, carol, missing}
	if _, err := h.ReadAdminPeerNames(ctx, all); err != nil {
		t.Fatalf("warm-up read: %v", err)
	}

	counter.reset()
	if _, err := h.ReadAdminPeerNames(ctx, []int{alice}); err != nil {
		t.Fatal(err)
	}
	one := counter.reset()
	names, err := h.ReadAdminPeerNames(ctx, all)
	if err != nil {
		t.Fatal(err)
	}
	several := counter.reset()
	if one == 0 || one != several {
		t.Fatalf("statements = %d for one account and %d for four IDs, want the same non-zero number", one, several)
	}

	if _, ok := names[missing]; ok {
		t.Errorf("names for an ID that is no account = %+v, want none", names[missing])
	}
	for label, id := range map[string]int{"alice": alice, "bob": bob, "carol": carol} {
		views, err := h.ReadAdminUserDevices(ctx, id)
		if err != nil {
			t.Fatalf("ReadAdminUserDevices(%s): %v", label, err)
		}
		want := AdminAccountPeerNames{Username: usernames[label], DeviceNames: map[string]string{}}
		for _, view := range views {
			want.DeviceNames[view.DeviceID] = view.DeviceName
		}
		if got, ok := names[id]; !ok || !reflect.DeepEqual(got, want) {
			t.Errorf("names for %s = %+v (present %v), want %+v", label, got, ok, want)
		}
	}

	counter.reset()
	devices, err := h.ReadAdminDevices(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n := counter.reset(); n > one+1 {
		t.Errorf("the device list sent %d statements, want at most %d whatever the number of accounts", n, one+1)
	}
	for label, id := range map[string]int{"alice": alice, "bob": bob, "carol": carol} {
		views, err := h.ReadAdminUserDevices(ctx, id)
		if err != nil {
			t.Fatalf("ReadAdminUserDevices(%s): %v", label, err)
		}
		want := map[string]AdminDeviceSummaryView{}
		for _, view := range views {
			want[view.DeviceID] = view.AdminDeviceSummaryView
		}
		got := map[string]AdminDeviceSummaryView{}
		for _, device := range devices {
			if device.UserID == id {
				got[device.DeviceID] = device
			}
		}
		if label == "bob" && got["tablet"].OverrideCount != 1 {
			t.Errorf("bob's tablet has %d overrides, want 1", got["tablet"].OverrideCount)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("listed devices for %s = %+v, want %+v", label, got, want)
		}
	}
	if got := names[alice].DeviceNames; got["living-room"] != "Living Room TV" || got["pixel"] != "Pixel" || len(got) != 2 {
		t.Errorf("alice's device names = %v, want Living Room TV and Pixel", got)
	}
	if got := names[carol]; got.Username != usernames["carol"] || len(got.DeviceNames) != 0 {
		t.Errorf("carol (no inventory rows) = %+v, want her username and no devices", got)
	}
}
