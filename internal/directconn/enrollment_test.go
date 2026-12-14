package directconn

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/darthShadow/shunpike/coordination/protocol"
	"github.com/darthShadow/shunpike/coordination/server"
	"github.com/darthShadow/shunpike/engine"

	"github.com/Silo-Server/silo-server/internal/tuning"
)

// Bulk revocation reads the store, so an entry that never registered (and so is
// absent from any peer cache) is revoked like the others.
func TestCoordinationRevoke(t *testing.T) {
	rows := []struct {
		name    string
		revoke  func(c *Coordination)
		revoked []string // devices of account 7 that must lose their entry; the rest keep it
		// otherGone is true when the other account's entry must go too.
		otherGone bool
	}{
		{name: "session", revoke: func(c *Coordination) { c.RevokeSession(t.Context(), 7, testSessionID) }, revoked: []string{"tv", "phone"}},
		{name: "session with no id selects nothing", revoke: func(c *Coordination) { c.RevokeSession(t.Context(), 7, "") }},
		{name: "same session id on another account", revoke: func(c *Coordination) { c.RevokeSession(t.Context(), 8, testSessionID) }, otherGone: true},
		{name: "profile on the device", revoke: func(c *Coordination) { c.RevokeProfileDevice(t.Context(), 7, "tv", "profile-1") }, revoked: []string{"tv"}},
		{name: "another profile on the device", revoke: func(c *Coordination) { c.RevokeProfileDevice(t.Context(), 7, "tv", "profile-2") }},
		{name: "account", revoke: func(c *Coordination) { c.RevokeAccount(t.Context(), 7) }, revoked: []string{"tv", "phone"}},
		{name: "account except a device", revoke: func(c *Coordination) { c.RevokeAccountExceptSession(t.Context(), 7, testSessionID, "tv") }, revoked: []string{"phone"}},
		{name: "account except no device", revoke: func(c *Coordination) { c.RevokeAccountExceptSession(t.Context(), 7, testSessionID, "") }, revoked: []string{"tv", "phone"}},
		{name: "account except a device it does not hold", revoke: func(c *Coordination) { c.RevokeAccountExceptSession(t.Context(), 7, testSessionID, "watch") }, revoked: []string{"tv", "phone"}},
		{name: "account except no session", revoke: func(c *Coordination) { c.RevokeAccountExceptSession(t.Context(), 7, "", "tv") }, revoked: []string{"tv", "phone"}},
		{name: "profile", revoke: func(c *Coordination) { c.RevokeProfile(t.Context(), 7, "profile-1") }, revoked: []string{"tv", "phone"}},
		{name: "another profile", revoke: func(c *Coordination) { c.RevokeProfile(t.Context(), 7, "profile-2") }},
		{name: "profile id on another account", revoke: func(c *Coordination) { c.RevokeProfile(t.Context(), 8, "profile-1") }, otherGone: true},
		{name: "empty profile id selects nothing", revoke: func(c *Coordination) { c.RevokeProfile(t.Context(), 7, "") }},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			clock := newTestClock()
			var dropped []protocol.NodeKey
			c, err := NewCoordination(CoordinationConfig{Store: newMemoryStore(), AuthSecret: testAuthSecret, Clock: clock.Now,
				OnRemoved: func(k protocol.NodeKey) { dropped = append(dropped, k) }})
			if err != nil {
				t.Fatal(err)
			}
			keys := map[string]protocol.NodeKey{"tv": testNodeKey(1), "phone": testNodeKey(2)}
			tickets := map[string]string{}
			for device, key := range keys {
				tickets[device] = enrollTestDevice(t, c, 7, device, key).Ticket
			}
			otherAccount := enrollTestDevice(t, c, 8, "tv", testNodeKey(3)).Ticket

			row.revoke(c)

			gone := map[string]bool{}
			for _, device := range row.revoked {
				gone[device] = true
			}
			for device, ticket := range tickets {
				_, _, err := c.Authorize(t.Context(), ticket)
				if gone[device] && !errors.Is(err, ErrInvalidTicket) {
					t.Errorf("%s: revoked device still authorizes: %v", device, err)
				}
				if !gone[device] && err != nil {
					t.Errorf("%s: unrelated device lost its entry: %v", device, err)
				}
			}
			if _, _, err := c.Authorize(t.Context(), otherAccount); errors.Is(err, ErrInvalidTicket) != row.otherGone {
				t.Errorf("another account's entry: err = %v, want revoked = %v", err, row.otherGone)
			}
			want := len(row.revoked)
			if row.otherGone {
				want++
			}
			if len(dropped) != want {
				t.Errorf("peer removal hook ran for %d keys, want %d", len(dropped), want)
			}
		})
	}
}

// issued names an entry a revocation test starts from: the device it is for and
// the login session that enrolled it.
type issued struct{ session, device string }

// An entry belongs to the login session that last enrolled or renewed it. A
// password change keeps an entry only when that session is the kept session and
// the device is the kept session's device. Ending one session withdraws what that
// session issued, whatever device label it named, and nothing else.
func TestCoordinationRevokeBySession(t *testing.T) {
	const kept, other = "session-kept", "session-other"
	rows := []struct {
		name     string
		enrolled []issued
		revoke   func(c *Coordination)
		// survivors are the devices of account 7 that keep their entry; the
		// rest must lose it.
		survivors []string
	}{
		{name: "password change keeps the kept session's entry on the kept device",
			enrolled:  []issued{{kept, "tv"}},
			revoke:    func(c *Coordination) { c.RevokeAccountExceptSession(t.Context(), 7, kept, "tv") },
			survivors: []string{"tv"}},
		{name: "password change withdraws the kept device's entry made by another session",
			enrolled: []issued{{other, "tv"}},
			revoke:   func(c *Coordination) { c.RevokeAccountExceptSession(t.Context(), 7, kept, "tv") }},
		{name: "password change withdraws the kept session's entry on another device",
			enrolled: []issued{{kept, "watch"}},
			revoke:   func(c *Coordination) { c.RevokeAccountExceptSession(t.Context(), 7, kept, "tv") }},
		{name: "password change among several entries keeps only the one that matches both",
			enrolled:  []issued{{kept, "tv"}, {kept, "watch"}, {other, "phone"}},
			revoke:    func(c *Coordination) { c.RevokeAccountExceptSession(t.Context(), 7, kept, "tv") },
			survivors: []string{"tv"}},
		{name: "password change with no kept device withdraws every entry",
			enrolled: []issued{{kept, "tv"}},
			revoke:   func(c *Coordination) { c.RevokeAccountExceptSession(t.Context(), 7, kept, "") }},
		{name: "password change with no kept session withdraws every entry",
			enrolled: []issued{{kept, "tv"}},
			revoke:   func(c *Coordination) { c.RevokeAccountExceptSession(t.Context(), 7, "", "tv") }},
		{name: "ending a session withdraws every entry it issued, under any device label",
			enrolled:  []issued{{other, "tv"}, {other, "phone"}, {kept, "watch"}},
			revoke:    func(c *Coordination) { c.RevokeSession(t.Context(), 7, other) },
			survivors: []string{"watch"}},
		{name: "ending a session that issued nothing withdraws nothing",
			enrolled:  []issued{{kept, "tv"}},
			revoke:    func(c *Coordination) { c.RevokeSession(t.Context(), 7, other) },
			survivors: []string{"tv"}},
		{name: "ending a session leaves the device's entry that a newer session renewed",
			enrolled:  []issued{{other, "tv"}, {kept, "tv"}},
			revoke:    func(c *Coordination) { c.RevokeSession(t.Context(), 7, other) },
			survivors: []string{"tv"}},
		// Account 8 holds an entry kept issued: ending kept on account 7
		// leaves it.
		{name: "ending several sessions withdraws what each issued, and only on the account",
			enrolled:  []issued{{other, "tv"}, {kept, "phone"}, {"session-third", "watch"}},
			revoke:    func(c *Coordination) { c.RevokeSessions(t.Context(), 7, []string{other, kept}) },
			survivors: []string{"watch"}},
		{name: "ending no sessions withdraws nothing",
			enrolled:  []issued{{kept, "tv"}},
			revoke:    func(c *Coordination) { c.RevokeSessions(t.Context(), 7, []string{""}) },
			survivors: []string{"tv"}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			clock := newTestClock()
			var dropped []protocol.NodeKey
			c, err := NewCoordination(CoordinationConfig{Store: newMemoryStore(), AuthSecret: testAuthSecret, Clock: clock.Now,
				OnRemoved: func(k protocol.NodeKey) { dropped = append(dropped, k) }})
			if err != nil {
				t.Fatal(err)
			}
			// The later of two entries for one device replaces the earlier.
			tickets := map[string]string{}
			for i, e := range row.enrolled {
				tickets[e.device] = enrollTestDeviceSession(t, c, 7, e.session, e.device, testNodeKey(byte(i+1))).Ticket
			}
			otherAccount := enrollTestDeviceSession(t, c, 8, kept, "tv", testNodeKey(100)).Ticket
			dropped = nil // a replacement above also reports the key it dropped

			row.revoke(c)

			alive := map[string]bool{}
			for _, device := range row.survivors {
				alive[device] = true
			}
			for device, ticket := range tickets {
				_, _, err := c.Authorize(t.Context(), ticket)
				if alive[device] && err != nil {
					t.Errorf("%s: entry that must stay was withdrawn: %v", device, err)
				}
				if !alive[device] && !errors.Is(err, ErrInvalidTicket) {
					t.Errorf("%s: entry that must go still authorizes: %v", device, err)
				}
			}
			if _, _, err := c.Authorize(t.Context(), otherAccount); err != nil {
				t.Errorf("another account's entry was withdrawn: %v", err)
			}
			if want := len(tickets) - len(row.survivors); len(dropped) != want {
				t.Errorf("peer removal hook ran for %d keys, want %d", len(dropped), want)
			}
		})
	}
}

// An enrollment without its issuing login session is refused and leaves no entry:
// no revocation could select it.
func TestEnrollNeedsTheIssuingSession(t *testing.T) {
	clock := newTestClock()
	store := newMemoryStore()
	c := newTestCoordination(t, store, clock)

	_, err := c.Enroll(t.Context(), EnrollRequest{UserID: 7, ProfileID: "profile-1", DeviceID: "tv", NodeKey: testNodeKey(1), ConnectionPath: "automatic"})

	if err == nil {
		t.Fatal("Enroll with no session succeeded")
	}
	if _, err := store.Device(t.Context(), deviceRef(7, "tv"), clock.Now()); !errors.Is(err, server.ErrNotFound) {
		t.Fatalf("entry after the refused enrollment: %v, want ErrNotFound", err)
	}
}

// A password change cannot tell whom an entry belongs to when its policy has no
// readable session, so it withdraws the entry.
func TestRevokeAccountExceptSessionWithdrawsEntriesWithNoReadableOwner(t *testing.T) {
	for name, policy := range map[string]string{
		"policy is not JSON":      "not json",
		"policy names no session": `{"connection_path":"automatic","profile_id":"profile-1"}`,
	} {
		t.Run(name, func(t *testing.T) {
			clock := newTestClock()
			store := newMemoryStore()
			c := newTestCoordination(t, store, clock)
			ref := deviceRef(7, "tv")
			if _, err := store.PutDevice(t.Context(), server.Device{Ref: ref, NodeKey: testNodeKey(1), Policy: []byte(policy), LeaseExpires: clock.Now().Add(enrollmentLease)}, maxDirectDevicesPerAccount, clock.Now()); err != nil {
				t.Fatal(err)
			}

			c.RevokeAccountExceptSession(t.Context(), 7, testSessionID, "tv")

			if _, err := store.Device(t.Context(), ref, clock.Now()); !errors.Is(err, server.ErrNotFound) {
				t.Fatalf("entry with no readable owner after the password change: %v, want ErrNotFound", err)
			}
		})
	}
}

// afterListStore runs after once, right after the first ListDevices answers: the
// window in which another request changes an entry a revocation has listed.
type afterListStore struct {
	CoordinationStore
	after func()
}

func (s *afterListStore) ListDevices(ctx context.Context, account server.AccountID, now time.Time) ([]server.Device, error) {
	devices, err := s.CoordinationStore.ListDevices(ctx, account, now)
	if f := s.after; f != nil {
		s.after = nil
		f()
	}
	return devices, err
}

// A revocation withdraws the entry it listed only while that entry is unchanged,
// and judges an entry that changed again against the same rule.
func TestCoordinationRevokeSessionReevaluatesAChangedEntry(t *testing.T) {
	const ending, surviving = "session-ending", "session-surviving"
	key := testNodeKey(1)
	t.Run("the audit marker flips: the ending session still owns the entry and it is withdrawn", func(t *testing.T) {
		clock := newTestClock()
		store := &afterListStore{CoordinationStore: newMemoryStore()}
		c := newTestCoordination(t, store, clock)
		ticket := enrollTestDeviceSession(t, c, 7, ending, "tv", key).Ticket
		store.after = func() {
			live, err := store.Device(t.Context(), deviceRef(7, "tv"), clock.Now())
			if err != nil {
				t.Errorf("Device = %v", err)
				return
			}
			var audited devicePolicy
			if err := json.Unmarshal(live.Policy, &audited); err != nil {
				t.Errorf("stored policy: %v", err)
				return
			}
			audited.Audited = true
			if swapped, err := store.SwapDevicePolicy(t.Context(), deviceRef(7, "tv"), key, live.Policy, marshalPolicy(audited), clock.Now()); err != nil || !swapped {
				t.Errorf("SwapDevicePolicy = %v, %v; want a write", swapped, err)
			}
		}

		c.RevokeSession(t.Context(), 7, ending)

		if _, _, err := c.Authorize(t.Context(), ticket); !errors.Is(err, ErrInvalidTicket) {
			t.Fatalf("entry the ending session still owns: %v, want invalid", err)
		}
	})
	t.Run("another session renews the entry: it stays", func(t *testing.T) {
		clock := newTestClock()
		store := &afterListStore{CoordinationStore: newMemoryStore()}
		c := newTestCoordination(t, store, clock)
		enrollTestDeviceSession(t, c, 7, ending, "tv", key)
		var renewed string
		store.after = func() { renewed = enrollTestDeviceSession(t, c, 7, surviving, "tv", key).Ticket }

		c.RevokeSession(t.Context(), 7, ending)

		if _, _, err := c.Authorize(t.Context(), renewed); err != nil {
			t.Fatalf("entry a surviving session renewed after the listing: %v", err)
		}
	})
	t.Run("password change: the kept session renews an entry listed as another session's: it stays", func(t *testing.T) {
		clock := newTestClock()
		store := &afterListStore{CoordinationStore: newMemoryStore()}
		c := newTestCoordination(t, store, clock)
		enrollTestDeviceSession(t, c, 7, ending, "tv", key)
		var renewed string
		store.after = func() { renewed = enrollTestDeviceSession(t, c, 7, surviving, "tv", key).Ticket }

		c.RevokeAccountExceptSession(t.Context(), 7, surviving, "tv")

		if _, _, err := c.Authorize(t.Context(), renewed); err != nil {
			t.Fatalf("entry the kept session renewed after the listing: %v", err)
		}
	})
}

// churnStore changes the live entry just before each conditional delete, so
// the policy the delete names never matches; deleteErr fails the delete instead.
// With only set, it churns that node key's entry alone and passes the others
// through.
type churnStore struct {
	CoordinationStore
	deletes   int
	deleteErr error
	only      *protocol.NodeKey
}

// ListDevices lists the churned entry first when only is set, so a revocation
// meets it before the account's other entries.
func (s *churnStore) ListDevices(ctx context.Context, account server.AccountID, now time.Time) ([]server.Device, error) {
	devices, err := s.CoordinationStore.ListDevices(ctx, account, now)
	if err != nil || s.only == nil {
		return devices, err
	}
	slices.SortStableFunc(devices, func(a, b server.Device) int {
		switch {
		case a.NodeKey == *s.only && b.NodeKey != *s.only:
			return -1
		case b.NodeKey == *s.only && a.NodeKey != *s.only:
			return 1
		}
		return 0
	})
	return devices, nil
}

func (s *churnStore) DeleteDeviceIf(ctx context.Context, ref server.DeviceRef, nodeKey protocol.NodeKey, policy []byte, now time.Time) (bool, error) {
	if s.only != nil && nodeKey != *s.only {
		return s.CoordinationStore.DeleteDeviceIf(ctx, ref, nodeKey, policy, now)
	}
	s.deletes++
	if s.deleteErr != nil {
		return false, s.deleteErr
	}
	live, err := s.Device(ctx, ref, now)
	if err != nil {
		return false, err
	}
	var p devicePolicy
	if err := json.Unmarshal(live.Policy, &p); err != nil {
		return false, err
	}
	changed := p
	changed.Audited = !p.Audited
	if _, err := s.SwapDevicePolicy(ctx, ref, nodeKey, live.Policy, marshalPolicy(changed), now); err != nil {
		return false, err
	}
	return s.CoordinationStore.DeleteDeviceIf(ctx, ref, nodeKey, policy, now)
}

// A revocation that keeps finding its entry changed stops after a bounded number
// of tries and logs once; the entry then lapses at its lease end. A failed delete
// is logged once with its reason.
func TestCoordinationRevokeSessionGivesUpAndLogsOnce(t *testing.T) {
	rows := []struct {
		name       string
		deleteErr  error
		wantReason string
		wantTries  int
	}{
		{name: "the entry keeps changing", wantReason: "reason=entry_changing", wantTries: revokeAttempts},
		{name: "the delete fails", deleteErr: server.ErrUnavailable, wantReason: "reason=state_store_unavailable", wantTries: 1},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			clock := newTestClock()
			store := &churnStore{CoordinationStore: newMemoryStore(), deleteErr: row.deleteErr}
			var logs bytes.Buffer
			c, err := NewCoordination(CoordinationConfig{Store: store, AuthSecret: testAuthSecret, Clock: clock.Now, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
			if err != nil {
				t.Fatal(err)
			}
			enrollTestDeviceSession(t, c, 7, "session-ending", "tv", testNodeKey(1))

			c.RevokeSession(t.Context(), 7, "session-ending")

			if store.deletes != row.wantTries {
				t.Errorf("conditional deletes = %d, want %d", store.deletes, row.wantTries)
			}
			if got := strings.Count(logs.String(), "direct connections: revocation failed"); got != 1 {
				t.Fatalf("revocation failure logged %d times, want once:\n%s", got, logs.String())
			}
			if !strings.Contains(logs.String(), row.wantReason) {
				t.Fatalf("log lacks %q:\n%s", row.wantReason, logs.String())
			}
		})
	}
}

// Ending several sessions of an account at once: an entry that keeps changing
// is skipped and logged once, and the account's other entries are still
// withdrawn, as separate RevokeSession calls would withdraw them.
func TestCoordinationRevokeSessionsGoesPastAChangingEntry(t *testing.T) {
	clock := newTestClock()
	churning := testNodeKey(1)
	store := &churnStore{CoordinationStore: newMemoryStore(), only: &churning}
	var logs bytes.Buffer
	c, err := NewCoordination(CoordinationConfig{Store: store, AuthSecret: testAuthSecret, Clock: clock.Now, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	first := enrollTestDeviceSession(t, c, 7, "session-one", "tv", churning)
	second := enrollTestDeviceSession(t, c, 7, "session-two", "phone", testNodeKey(2))

	c.RevokeSessions(t.Context(), 7, []string{"session-one", "session-two"})

	if _, _, err := c.Authorize(t.Context(), second.Ticket); err == nil {
		t.Fatal("the steady entry kept its ticket after the changing one was skipped")
	}
	if _, _, err := c.Authorize(t.Context(), first.Ticket); err != nil {
		t.Fatalf("the changing entry should lapse at its lease end, not now: %v", err)
	}
	if got := strings.Count(logs.String(), "direct connections: revocation failed"); got != 1 {
		t.Fatalf("revocation failure logged %d times, want once:\n%s", got, logs.String())
	}
	if !strings.Contains(logs.String(), "reason=entry_changing") {
		t.Fatalf("log lacks reason=entry_changing:\n%s", logs.String())
	}
}

// A store failure does not fail the event: the entry lapses at its lease end.
func TestCoordinationRevokeStoreFailureIsLoggedOnce(t *testing.T) {
	clock := newTestClock()
	store := &outageStore{CoordinationStore: newMemoryStore()}
	var logs bytes.Buffer
	c, err := NewCoordination(CoordinationConfig{Store: store, AuthSecret: testAuthSecret, Clock: clock.Now,
		Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	for _, device := range []string{"tv", "phone"} {
		enrollTestDevice(t, c, 7, device, testNodeKey(byte(len(device))))
	}
	store.fail = true
	c.RevokeAccount(t.Context(), 7)
	if got := strings.Count(logs.String(), "direct connections: revocation failed"); got != 1 {
		t.Fatalf("revocation failure logged %d times, want once:\n%s", got, logs.String())
	}
	if !strings.Contains(logs.String(), "reason=state_store_unavailable") {
		t.Fatalf("log lacks the reason:\n%s", logs.String())
	}
}

// The ticket expiry, the reported expires_at and the stored lease end are the
// same instant even when the clock has a fractional second.
func TestEnrollmentExpiryAgreesToTheSecond(t *testing.T) {
	clock := newTestClock()
	clock.Advance(700 * time.Millisecond)
	store := newMemoryStore()
	c := newTestCoordination(t, store, clock)

	enrollment := enrollTestDevice(t, c, 7, "tv", testNodeKey(1))

	principal, device, err := c.Authorize(t.Context(), enrollment.Ticket)
	if err != nil {
		t.Fatal(err)
	}
	if !principal.Expires.Equal(enrollment.ExpiresAt) || !device.LeaseExpires.Equal(enrollment.ExpiresAt) {
		t.Fatalf("ticket expiry %v, reported expiry %v, stored lease end %v; want one instant", principal.Expires, enrollment.ExpiresAt, device.LeaseExpires)
	}
}

// CapabilityHost reads no settings: it answers from the values the service last
// read, so the coordination requests of every enrolled device cost no settings
// read. Before the first read it says so. A disable is visible at once, while
// the engine is still stopping, and the engine's state is reported apart.
func TestCapabilityHostReadsNoSettings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &failingSettings{memorySettings: &memorySettings{values: map[string]string{
			"direct_connections.enabled":      "true",
			"direct_connections.stun_servers": "stun1.example.org:3478, stun2.example.org:3478",
		}}}
		cfg := testConfig(store.memorySettings)
		cfg.Settings = store
		cfg.SecretKey = bytes.Repeat([]byte{0x41}, 32)
		cfg.Tuning, _ = tuning.Parse(func(string) string { return "" })
		cfg.recheckInterval = -1
		var mu sync.Mutex
		var events []string
		stopStarted, release := make(chan struct{}), make(chan struct{})
		cfg.newEngine = func(_ context.Context, c engine.Config) (engineHandle, error) {
			// Close holds the engine in its stop until the test releases it.
			return &lifecycleEngine{port: c.Port, changed: make(chan struct{}, 1), events: &events, eventsMu: &mu, id: 1, closeStarted: stopStarted, closeRelease: release}, nil
		}
		svc := New(context.Background(), cfg)
		releaseStop := sync.OnceFunc(func() { close(release) })
		defer shutdownService(t, svc)
		defer releaseStop()

		if _, err := svc.CapabilityHost(t.Context()); !errors.Is(err, ErrSettingsNotRead) {
			t.Fatalf("CapabilityHost before any read = %v, want an error wrapping ErrSettingsNotRead", err)
		}
		if err := svc.SettingsChanged(t.Context()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if n := store.reads.Load(); n != 1 {
			t.Fatalf("settings reads after the first read = %d, want 1", n)
		}
		wantServers := []string{"stun1.example.org:3478", "stun2.example.org:3478"}
		for range 5 {
			host, err := svc.CapabilityHost(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if !host.Enabled || !host.EngineRunning || !slices.Equal(host.STUNServers, wantServers) {
				t.Fatalf("CapabilityHost = %+v, want enabled, the engine running and servers %q", host, wantServers)
			}
		}
		if n := store.reads.Load(); n != 1 {
			t.Fatalf("settings reads after five CapabilityHost calls = %d, want 1", n)
		}

		// The service reads the disable and stops the engine, which does not
		// finish yet. The capability follows the toggle at once.
		svc.setEngineSettings(settings{enabled: false, stunServers: store.values["direct_connections.stun_servers"]}, true)
		<-stopStarted
		host, err := svc.CapabilityHost(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if host.Enabled || !host.EngineRunning {
			t.Fatalf("CapabilityHost while the engine stops = %+v, want disabled with the engine still running", host)
		}
		releaseStop()
		synctest.Wait()
		if host, err = svc.CapabilityHost(t.Context()); err != nil || host.Enabled || host.EngineRunning || host.Available {
			t.Fatalf("CapabilityHost after the engine stopped = %+v, %v, want disabled with the engine stopped", host, err)
		}
		if n := store.reads.Load(); n != 1 {
			t.Fatalf("settings reads at the end = %d, want 1", n)
		}
	})
}

// An enrollment whose login session ended while it ran withdraws the entry it
// wrote and is refused, and so is one whose session cannot be checked. The check
// runs after the write, so a revocation that lists entries before the write still
// leaves no entry behind.
func TestEnrollWithdrawsAnEntryWhoseLoginSessionEnded(t *testing.T) {
	for _, tc := range []struct {
		name      string
		active    bool
		checkErr  error
		wantErr   error
		wantEntry bool
	}{
		{name: "session ended", wantErr: ErrSessionEnded},
		{name: "session check fails", checkErr: errors.New("postgres down"), wantErr: server.ErrUnavailable},
		{name: "session live", active: true, wantEntry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := newTestClock()
			store := newMemoryStore()
			ref := deviceRef(7, "tv")
			c, err := NewCoordination(CoordinationConfig{Store: store, AuthSecret: testAuthSecret, Clock: clock.Now,
				SessionActive: func(ctx context.Context, sessionID string) (bool, error) {
					if sessionID != testSessionID {
						t.Errorf("session checked = %q, want %q", sessionID, testSessionID)
					}
					if _, err := store.Device(ctx, ref, clock.Now()); err != nil {
						t.Errorf("entry when the session is checked: %v, want it already written", err)
					}
					return tc.active, tc.checkErr
				}})
			if err != nil {
				t.Fatal(err)
			}

			enrollment, err := c.Enroll(t.Context(), EnrollRequest{UserID: 7, ProfileID: "profile-1", SessionID: testSessionID, DeviceID: "tv", NodeKey: testNodeKey(1), ConnectionPath: "automatic"})

			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) || enrollment.Ticket != "" {
					t.Fatalf("Enroll = ticket issued %t, %v; want %v and no ticket", enrollment.Ticket != "", err, tc.wantErr)
				}
			} else if err != nil {
				t.Fatalf("Enroll: %v", err)
			}
			_, err = store.Device(t.Context(), ref, clock.Now())
			if gone := errors.Is(err, server.ErrNotFound); gone == tc.wantEntry {
				t.Fatalf("entry after Enroll: %v, want present %t", err, tc.wantEntry)
			}
		})
	}
}

// A revocation runs to its end when its request has been canceled, as it does
// when a client disconnects right after it signs out.
func TestRevokeSessionRunsPastACanceledRequest(t *testing.T) {
	clock := newTestClock()
	c := newTestCoordination(t, nil, clock)
	ticket := enrollTestDevice(t, c, 7, "tv", testNodeKey(1)).Ticket
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	c.RevokeSession(ctx, 7, testSessionID)

	if _, _, err := c.Authorize(t.Context(), ticket); !errors.Is(err, ErrInvalidTicket) {
		t.Fatalf("ticket after a revocation on a canceled request: %v, want invalid", err)
	}
}

// A profile revocation withdraws the entry it listed only while that entry is
// unchanged: an entry that another profile renewed after the listing stays.
func TestProfileRevocationKeepsAnEntryAnotherProfileRenewed(t *testing.T) {
	for name, revoke := range map[string]func(c *Coordination){
		"profile deleted":     func(c *Coordination) { c.RevokeProfile(t.Context(), 7, "profile-1") },
		"profile device gone": func(c *Coordination) { c.RevokeProfileDevice(t.Context(), 7, "tv", "profile-1") },
	} {
		t.Run(name, func(t *testing.T) {
			clock := newTestClock()
			store := &afterListStore{CoordinationStore: newMemoryStore()}
			c := newTestCoordination(t, store, clock)
			key := testNodeKey(1)
			enrollTestDevice(t, c, 7, "tv", key)
			var renewed Enrollment
			store.after = func() {
				var err error
				renewed, err = c.Enroll(t.Context(), EnrollRequest{UserID: 7, ProfileID: "profile-2", SessionID: testSessionID, DeviceID: "tv", NodeKey: key, ConnectionPath: "automatic"})
				if err != nil {
					t.Errorf("renewal as profile-2: %v", err)
				}
			}

			revoke(c)

			if _, _, err := c.Authorize(t.Context(), renewed.Ticket); err != nil {
				t.Fatalf("ticket of the entry another profile renewed after the listing: %v, want valid", err)
			}
		})
	}
}

// afterReadStore runs after once, right after the first Device read answers: the
// window between an enrollment's read of the stored key and its write.
type afterReadStore struct {
	CoordinationStore
	after func()
}

func (s *afterReadStore) Device(ctx context.Context, ref server.DeviceRef, now time.Time) (server.Device, error) {
	d, err := s.CoordinationStore.Device(ctx, ref, now)
	if f := s.after; f != nil {
		s.after = nil
		f()
	}
	return d, err
}

// When two enrollments re-key one device at once, the second write replaces the
// first one's key, and that key is the one reported as removed, not the key the
// second enrollment read before the first wrote.
func TestConcurrentRekeyRemovesTheKeyTheWriteReplaced(t *testing.T) {
	clock := newTestClock()
	store := &afterReadStore{CoordinationStore: newMemoryStore()}
	var removed []protocol.NodeKey
	c, err := NewCoordination(CoordinationConfig{Store: store, AuthSecret: testAuthSecret, Clock: clock.Now,
		OnRemoved: func(k protocol.NodeKey) { removed = append(removed, k) }})
	if err != nil {
		t.Fatal(err)
	}
	first, middle, last := testNodeKey(1), testNodeKey(2), testNodeKey(3)
	enrollTestDevice(t, c, 7, "tv", first)
	// The next enrollment reads the stored key (first); then another enrollment
	// replaces it with middle before this one writes last.
	store.after = func() { enrollTestDevice(t, c, 7, "tv", middle) }

	enrollTestDevice(t, c, 7, "tv", last)

	if !slices.Contains(removed, middle) {
		t.Fatalf("keys reported removed = %v, want the replaced middle key %v among them", removed, middle)
	}
}

// lostReplyStore applies a device write and then reports it as failed, as Redis
// does when the connection drops after the server applied the command and before
// the reply arrived.
type lostReplyStore struct{ CoordinationStore }

func (s lostReplyStore) PutDeviceReplacing(ctx context.Context, d server.Device, replacing []byte, maxPerAccount int, now time.Time) (protocol.NodeKey, error) {
	if _, err := s.CoordinationStore.PutDeviceReplacing(ctx, d, replacing, maxPerAccount, now); err != nil {
		return protocol.NodeKey{}, err
	}
	return protocol.NodeKey{}, fmt.Errorf("%w: reply lost", server.ErrUnavailable)
}

// A device write that returns an unavailable error may have been applied. The
// enrollment is refused and the entry the write may have made is withdrawn, so a
// revocation that ran before the write cannot leave it behind.
func TestEnrollWithdrawsAWriteWhoseReplyWasLost(t *testing.T) {
	clock := newTestClock()
	store := newMemoryStore()
	c := newTestCoordination(t, lostReplyStore{store}, clock)

	enrollment, err := c.Enroll(t.Context(), EnrollRequest{UserID: 7, ProfileID: "profile-1", SessionID: testSessionID, DeviceID: "tv", NodeKey: testNodeKey(1), ConnectionPath: "automatic"})

	if !errors.Is(err, server.ErrUnavailable) || enrollment.Ticket != "" {
		t.Fatalf("Enroll = ticket issued %t, %v; want server.ErrUnavailable and no ticket", enrollment.Ticket != "", err)
	}
	if _, err := store.Device(t.Context(), deviceRef(7, "tv"), clock.Now()); !errors.Is(err, server.ErrNotFound) {
		t.Fatalf("entry after the refused enrollment: %v, want none", err)
	}
}

// cancelAfterWriteStore cancels the request once the device write has been
// applied: a client that gives up between the write and the session check.
type cancelAfterWriteStore struct {
	CoordinationStore
	cancel context.CancelFunc
}

func (s cancelAfterWriteStore) PutDeviceReplacing(ctx context.Context, d server.Device, replacing []byte, maxPerAccount int, now time.Time) (protocol.NodeKey, error) {
	replaced, err := s.CoordinationStore.PutDeviceReplacing(ctx, d, replacing, maxPerAccount, now)
	s.cancel()
	return replaced, err
}

// A request that is canceled after its write does not withdraw the entry: the
// session check runs on its own context, and a live session keeps the entry. The
// check fails only when the check itself cannot answer.
func TestEnrollSessionCheckRunsPastACanceledRequest(t *testing.T) {
	clock := newTestClock()
	store := newMemoryStore()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c, err := NewCoordination(CoordinationConfig{Store: cancelAfterWriteStore{store, cancel}, AuthSecret: testAuthSecret, Clock: clock.Now,
		SessionActive: func(ctx context.Context, _ string) (bool, error) {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			return true, nil
		}})
	if err != nil {
		t.Fatal(err)
	}

	enrollment, err := c.Enroll(ctx, EnrollRequest{UserID: 7, ProfileID: "profile-1", SessionID: testSessionID, DeviceID: "tv", NodeKey: testNodeKey(1), ConnectionPath: "automatic"})

	if err != nil || enrollment.Ticket == "" {
		t.Fatalf("Enroll after the request was canceled = ticket issued %t, %v; want a ticket", enrollment.Ticket != "", err)
	}
	if _, err := store.Device(t.Context(), deviceRef(7, "tv"), clock.Now()); err != nil {
		t.Fatalf("entry after the canceled request: %v, want it kept", err)
	}
}

// renewBeforeDeleteStore runs renew just before each conditional delete of the
// device "tv", so that every delete finds the entry changed.
type renewBeforeDeleteStore struct {
	CoordinationStore
	renew func()
}

func (s *renewBeforeDeleteStore) DeleteDeviceIf(ctx context.Context, ref server.DeviceRef, nodeKey protocol.NodeKey, policy []byte, now time.Time) (bool, error) {
	if ref.Device == "tv" && s.renew != nil {
		s.renew()
	}
	return s.CoordinationStore.DeleteDeviceIf(ctx, ref, nodeKey, policy, now)
}

// A profile revocation judges the entry it read after its last delete missed. An
// entry that another profile took over by then is skipped, and the revocation
// goes on to the profile's other entries instead of ending with an error.
func TestProfileRevocationGoesOnPastAnEntryAnotherProfileTookOver(t *testing.T) {
	clock := newTestClock()
	store := &renewBeforeDeleteStore{CoordinationStore: newMemoryStore()}
	var logs bytes.Buffer
	c, err := NewCoordination(CoordinationConfig{Store: store, AuthSecret: testAuthSecret, Clock: clock.Now, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	key := testNodeKey(1)
	enrollTestDevice(t, c, 7, "tv", key)
	phone := enrollTestDevice(t, c, 7, "phone", testNodeKey(2)).Ticket
	// The first revokeAttempts-1 renewals keep the entry with profile-1, so each
	// read is judged against the profile again; the last hands it to profile-2.
	var renewed Enrollment
	deletes := 0
	store.renew = func() {
		deletes++
		profile := "profile-1"
		if deletes == revokeAttempts {
			profile = "profile-2"
		}
		var err error
		renewed, err = c.Enroll(t.Context(), EnrollRequest{UserID: 7, ProfileID: profile, SessionID: testSessionID, DeviceID: "tv", NodeKey: key, ConnectionPath: "automatic"})
		if err != nil {
			t.Errorf("renewal as %s: %v", profile, err)
		}
	}

	c.RevokeProfile(t.Context(), 7, "profile-1")

	if deletes != revokeAttempts {
		t.Fatalf("conditional deletes of the changing entry = %d, want %d", deletes, revokeAttempts)
	}
	if strings.Contains(logs.String(), "revocation failed") {
		t.Fatalf("the revocation failed although the last read showed another owner:\n%s", logs.String())
	}
	if _, _, err := c.Authorize(t.Context(), phone); !errors.Is(err, ErrInvalidTicket) {
		t.Fatalf("the profile's other entry after the revocation: %v, want withdrawn", err)
	}
	if _, _, err := c.Authorize(t.Context(), renewed.Ticket); err != nil {
		t.Fatalf("the entry another profile took over: %v, want it kept", err)
	}
}

// observeWriteStore calls afterWrite with the stored entry right after each
// device write returns, before the enrollment does anything else.
type observeWriteStore struct {
	CoordinationStore
	afterWrite func(server.Device)
}

func (s *observeWriteStore) PutDeviceReplacing(ctx context.Context, d server.Device, replacing []byte, maxPerAccount int, now time.Time) (protocol.NodeKey, error) {
	replaced, err := s.CoordinationStore.PutDeviceReplacing(ctx, d, replacing, maxPerAccount, now)
	if err == nil && s.afterWrite != nil {
		if stored, readErr := s.Device(ctx, d.Ref, now); readErr == nil {
			s.afterWrite(stored)
		}
	}
	return replaced, err //nolint:wrapcheck // A test double passes the store's result through.
}

// loseNextReplyStore applies the next device write when lose is set and reports
// it as failed with server.ErrUnavailable. afterLoss, when set, runs once right
// after that write, before the failure is returned.
type loseNextReplyStore struct {
	CoordinationStore
	lose      bool
	afterLoss func()
}

func (s *loseNextReplyStore) PutDeviceReplacing(ctx context.Context, d server.Device, replacing []byte, maxPerAccount int, now time.Time) (protocol.NodeKey, error) {
	replaced, err := s.CoordinationStore.PutDeviceReplacing(ctx, d, replacing, maxPerAccount, now)
	if err != nil || !s.lose {
		return replaced, err //nolint:wrapcheck // A test double passes the store's result through.
	}
	s.lose = false
	if after := s.afterLoss; after != nil {
		s.afterLoss = nil
		after()
	}
	return protocol.NodeKey{}, fmt.Errorf("%w: reply lost", server.ErrUnavailable)
}

// auditingCoordination is a coordination whose audit always succeeds, so the
// entries it enrolls carry the audit marker once enrolled.
func auditingCoordination(t *testing.T, store CoordinationStore, removed func(protocol.NodeKey)) *Coordination {
	t.Helper()
	c, err := NewCoordination(CoordinationConfig{Store: store, AuthSecret: testAuthSecret, Clock: newTestClock().Now, OnRemoved: removed,
		Logger: slog.New(slog.DiscardHandler),
		Audit:  func(context.Context, string, protocol.NodeKey) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func enrollKey(t *testing.T, c *Coordination, key protocol.NodeKey) {
	t.Helper()
	if _, err := c.Enroll(t.Context(), EnrollRequest{UserID: 7, ProfileID: "profile-1", SessionID: testSessionID, DeviceID: "tv", NodeKey: key, ConnectionPath: "automatic"}); err != nil {
		t.Fatalf("Enroll(%v) = %v", key, err)
	}
}

// A write that replaces another key stores a policy without the audit marker in
// the same store call, so no request reads the entry as audited between the
// write and the enrollment's own audit. The audit then marks it. When the login
// session ends while that write is in flight, the session check withdraws the
// replacing bytes the store holds, and the entry is gone after Enroll returns.
func TestReplacementCarriesNoAuditMarkerBeforeItsAudit(t *testing.T) {
	for _, tc := range []struct {
		name       string
		endSession bool
	}{
		{name: "session live"},
		{name: "session ended", endSession: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			race := &raceBeforeWriteStore{CoordinationStore: newMemoryStore()}
			var marked []bool
			store := &observeWriteStore{CoordinationStore: race, afterWrite: func(d server.Device) { marked = append(marked, policyAudited(d.Policy)) }}
			sessionEnded := false
			c, err := NewCoordination(CoordinationConfig{Store: store, AuthSecret: testAuthSecret, Clock: newTestClock().Now,
				Logger:        slog.New(slog.DiscardHandler),
				Audit:         func(context.Context, string, protocol.NodeKey) error { return nil },
				SessionActive: func(context.Context, string) (bool, error) { return !sessionEnded, nil }})
			if err != nil {
				t.Fatal(err)
			}
			enrollKey(t, c, testNodeKey(1))
			// The renewal of key 1 reads key 1, audited; key 2 lands before its write.
			race.before = func() {
				enrollKey(t, c, testNodeKey(2))
				sessionEnded = tc.endSession
			}

			_, err = c.Enroll(t.Context(), EnrollRequest{UserID: 7, ProfileID: "profile-1", SessionID: testSessionID, DeviceID: "tv", NodeKey: testNodeKey(1), ConnectionPath: "automatic"})

			if want := []bool{false, false, false}; !slices.Equal(marked, want) {
				t.Fatalf("audit marker of the entry right after each write = %v, want %v: the write over another key stored the marker", marked, want)
			}
			stored, readErr := race.Device(t.Context(), deviceRef(7, "tv"), c.clock())
			if tc.endSession {
				if !errors.Is(err, ErrSessionEnded) {
					t.Fatalf("Enroll = %v, want ErrSessionEnded", err)
				}
				if !errors.Is(readErr, server.ErrNotFound) {
					t.Fatalf("entry after the session check refused the replacement: %v, want none: the withdrawal must match the replacing bytes", readErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Enroll = %v", err)
			}
			if readErr != nil || !policyAudited(stored.Policy) {
				t.Fatalf("entry after the audit = audited %t, %v; want the audit to have marked it", policyAudited(stored.Policy), readErr)
			}
		})
	}
}

// When the write that displaced another key returns an unavailable error, the
// store may hold the replacing policy, so the withdrawal tries it as well as the
// policy the request built. The withdrawal matches this request's revision only,
// so a later revision written before it runs stays.
func TestUnavailableReplacingWriteIsWithdrawn(t *testing.T) {
	t.Run("the request's own entry is withdrawn", func(t *testing.T) {
		race := &raceBeforeWriteStore{CoordinationStore: newMemoryStore()}
		store := &loseNextReplyStore{CoordinationStore: race}
		c := auditingCoordination(t, store, nil)
		enrollKey(t, c, testNodeKey(1))
		race.before = func() {
			enrollKey(t, c, testNodeKey(2))
			store.lose = true
		}

		_, err := c.Enroll(t.Context(), EnrollRequest{UserID: 7, ProfileID: "profile-1", SessionID: testSessionID, DeviceID: "tv", NodeKey: testNodeKey(1), ConnectionPath: "automatic"})

		if !errors.Is(err, server.ErrUnavailable) {
			t.Fatalf("Enroll = %v, want server.ErrUnavailable", err)
		}
		if _, err := race.Device(t.Context(), deviceRef(7, "tv"), c.clock()); !errors.Is(err, server.ErrNotFound) {
			t.Fatalf("entry after the refused replacing write: %v, want none", err)
		}
	})

	t.Run("a later revision written after it survives", func(t *testing.T) {
		race := &raceBeforeWriteStore{CoordinationStore: newMemoryStore()}
		var lostRevision string
		store := &loseNextReplyStore{CoordinationStore: race}
		c := auditingCoordination(t, store, nil)
		enrollKey(t, c, testNodeKey(1))
		race.before = func() {
			enrollKey(t, c, testNodeKey(2))
			store.lose = true
		}
		// Right after the write that applied and lost its reply, a later request
		// renews the same key: its entry carries another revision.
		store.afterLoss = func() {
			stored, err := race.Device(t.Context(), deviceRef(7, "tv"), c.clock())
			if err != nil {
				t.Errorf("entry after the write whose reply was lost: %v, want it stored", err)
				return
			}
			lostRevision = policyRevision(stored.Policy)
			enrollKey(t, c, testNodeKey(1))
		}

		_, err := c.Enroll(t.Context(), EnrollRequest{UserID: 7, ProfileID: "profile-1", SessionID: testSessionID, DeviceID: "tv", NodeKey: testNodeKey(1), ConnectionPath: "automatic"})

		if !errors.Is(err, server.ErrUnavailable) {
			t.Fatalf("Enroll = %v, want server.ErrUnavailable", err)
		}
		stored, err := race.Device(t.Context(), deviceRef(7, "tv"), c.clock())
		if err != nil {
			t.Fatalf("entry after the withdrawal: %v, want the later revision to stand", err)
		}
		if got := policyRevision(stored.Policy); got == "" || got == lostRevision {
			t.Fatalf("revision of the entry after the withdrawal = %q, want a revision other than the withdrawn request's %q", got, lostRevision)
		}
	})
}

// Withdraw reads the entry again when a concurrent enrollment re-keys it between
// the read and the delete, and reports the key of the entry it removed.
func TestWithdrawRacesAReKey(t *testing.T) {
	store := &afterReadStore{CoordinationStore: newMemoryStore()}
	var removed []protocol.NodeKey
	c := auditingCoordination(t, store, func(k protocol.NodeKey) { removed = append(removed, k) })
	first, second := testNodeKey(1), testNodeKey(2)
	enrollKey(t, c, first)
	store.after = func() { enrollKey(t, c, second) }

	if err := c.Withdraw(t.Context(), 7, "tv"); err != nil {
		t.Fatalf("Withdraw = %v", err)
	}

	if _, err := store.Device(t.Context(), deviceRef(7, "tv"), c.clock()); !errors.Is(err, server.ErrNotFound) {
		t.Fatalf("entry after Withdraw: %v, want none", err)
	}
	if !slices.Contains(removed, second) {
		t.Fatalf("keys reported removed = %v, want the re-keyed entry's key %v among them", removed, second)
	}
}

// An entry that changes before every delete is given up on after revokeAttempts
// tries, with an error that reads as a store outage; nothing is reported
// removed for it.
func TestWithdrawGivesUpOnAnEntryThatKeepsChanging(t *testing.T) {
	store := &renewBeforeDeleteStore{CoordinationStore: newMemoryStore()}
	var removed []protocol.NodeKey
	c := auditingCoordination(t, store, func(k protocol.NodeKey) { removed = append(removed, k) })
	key := testNodeKey(1)
	enrollKey(t, c, key)
	deletes := 0
	store.renew = func() {
		deletes++
		enrollKey(t, c, key)
	}

	err := c.Withdraw(t.Context(), 7, "tv")

	if !errors.Is(err, errEntryChanging) || !errors.Is(err, server.ErrUnavailable) {
		t.Fatalf("Withdraw = %v, want errEntryChanging that also matches server.ErrUnavailable", err)
	}
	if deletes != revokeAttempts {
		t.Fatalf("conditional deletes = %d, want %d", deletes, revokeAttempts)
	}
	if len(removed) != 0 {
		t.Fatalf("keys reported removed = %v, want none for an entry that was not removed", removed)
	}
}

// lostDeleteReplyStore applies the next conditional delete and reports it as not
// removed, as a client's own retry does after the first reply was lost.
// afterLoss, when set, runs once right after that delete, before it returns: a
// later enrollment lands in the slot the applied delete emptied.
type lostDeleteReplyStore struct {
	CoordinationStore
	lose      bool
	afterLoss func()
}

func (s *lostDeleteReplyStore) DeleteDeviceIf(ctx context.Context, ref server.DeviceRef, nodeKey protocol.NodeKey, policy []byte, now time.Time) (bool, error) {
	removed, err := s.CoordinationStore.DeleteDeviceIf(ctx, ref, nodeKey, policy, now)
	if err != nil || !s.lose {
		return removed, err //nolint:wrapcheck // A test double passes the store's result through.
	}
	s.lose = false
	if after := s.afterLoss; after != nil {
		s.afterLoss = nil
		after()
	}
	return false, nil
}

// A delete the store applied but reported as not removed leaves nothing for the
// reread to find, so Withdraw succeeds and invalidates the key it last read.
func TestWithdrawInvalidatesAfterALostDeleteReply(t *testing.T) {
	store := &lostDeleteReplyStore{CoordinationStore: newMemoryStore()}
	var removed []protocol.NodeKey
	c := auditingCoordination(t, store, func(k protocol.NodeKey) { removed = append(removed, k) })
	key := testNodeKey(1)
	enrollKey(t, c, key)
	store.lose = true

	if err := c.Withdraw(t.Context(), 7, "tv"); err != nil {
		t.Fatalf("Withdraw = %v, want success: the reread finds no entry", err)
	}

	if !slices.Equal(removed, []protocol.NodeKey{key}) {
		t.Fatalf("keys reported removed = %v, want [%v]", removed, key)
	}
}

// A delete the store applied but reported as not removed can leave the slot to a
// later enrollment before the reread. Withdraw then deletes that entry too, and
// both keys are invalidated: the one it read first is no longer in the store, and
// no later call would name it.
func TestWithdrawInvalidatesTheFirstKeyWhenALaterEnrollmentTookItsSlot(t *testing.T) {
	store := &lostDeleteReplyStore{CoordinationStore: newMemoryStore()}
	var removed []protocol.NodeKey
	c := auditingCoordination(t, store, func(k protocol.NodeKey) { removed = append(removed, k) })
	first, second := testNodeKey(1), testNodeKey(2)
	enrollKey(t, c, first)
	store.lose = true
	store.afterLoss = func() { enrollKey(t, c, second) }

	if err := c.Withdraw(t.Context(), 7, "tv"); err != nil {
		t.Fatalf("Withdraw = %v, want success", err)
	}

	if _, err := store.Device(t.Context(), deviceRef(7, "tv"), c.clock()); !errors.Is(err, server.ErrNotFound) {
		t.Fatalf("entry after Withdraw: %v, want none", err)
	}
	if !slices.Contains(removed, first) {
		t.Fatalf("keys reported removed = %v, want the key whose delete applied (%v) among them", removed, first)
	}
	if !slices.Contains(removed, second) {
		t.Fatalf("keys reported removed = %v, want the later entry's key (%v) among them", removed, second)
	}
}

// failingReadStore fails every device read.
type failingReadStore struct {
	CoordinationStore
	err error
}

func (s failingReadStore) Device(context.Context, server.DeviceRef, time.Time) (server.Device, error) {
	return server.Device{}, s.err
}

// A read that fails is an unknown entry, not an absent one: Withdraw returns the
// error, wrapped so it still reads as a store outage, and deletes nothing.
func TestWithdrawReturnsAFailedRead(t *testing.T) {
	mem := newMemoryStore()
	c := auditingCoordination(t, failingReadStore{CoordinationStore: mem, err: fmt.Errorf("%w: read failed", server.ErrUnavailable)}, nil)
	if _, err := mem.PutDeviceReplacing(t.Context(), server.Device{Ref: deviceRef(7, "tv"), NodeKey: testNodeKey(1), Policy: marshalPolicy(devicePolicy{SessionID: testSessionID}), LeaseExpires: c.clock().Add(time.Hour)}, nil, maxDirectDevicesPerAccount, c.clock()); err != nil {
		t.Fatal(err)
	}

	err := c.Withdraw(t.Context(), 7, "tv")

	if !errors.Is(err, server.ErrUnavailable) {
		t.Fatalf("Withdraw = %v, want an error matching server.ErrUnavailable", err)
	}
	if _, err := mem.Device(t.Context(), deviceRef(7, "tv"), c.clock()); err != nil {
		t.Fatalf("entry after the failed read: %v, want it kept", err)
	}
}
