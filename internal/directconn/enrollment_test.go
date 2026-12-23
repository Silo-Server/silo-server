package directconn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/darthShadow/shunpike/coordination/protocol"
	"github.com/darthShadow/shunpike/coordination/server"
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
