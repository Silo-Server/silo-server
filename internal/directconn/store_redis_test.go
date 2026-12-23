package directconn

import (
	"context"
	"errors"
	"maps"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/darthShadow/shunpike/coordination/protocol"
	"github.com/darthShadow/shunpike/coordination/server"
	"github.com/darthShadow/shunpike/coordination/server/storetest"
	"github.com/redis/go-redis/v9"
)

// The store cases below run against miniredis. The disposable-Redis lab file
// (store_redis_lab_test.go) keeps the cases that need a real server and shares
// these fixtures with it.
var labLabels = []string{"api", "host"}

var labNow = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// labFence is the presence ID the test stores write host entries and
// confirmations under; seedLease makes it the engine lease's value.
const labFence = "test-replica:fence"

// seedLease sets the engine lease to fence with no expiry, as the replica
// monitor of the process with that presence ID would.
func seedLease(t *testing.T, client *redis.Client, fence string) {
	t.Helper()
	if err := client.Set(t.Context(), engineLeaseKey, fence, 0).Err(); err != nil {
		t.Fatalf("seed engine lease: %v", err)
	}
}

func labDevice(account, id string, key byte) server.Device {
	return server.Device{
		Ref:          server.DeviceRef{Account: server.AccountID(account), Device: server.DeviceID(id)},
		NodeKey:      protocol.NodeKey{key},
		Policy:       []byte("direct"),
		LeaseExpires: labNow.Add(time.Minute),
	}
}

func labRegistration(d server.Device) protocol.Registration {
	return protocol.Registration{NodeKey: d.NodeKey, DiscoKey: protocol.DiscoKey{1}, Endpoints: []netip.AddrPort{netip.MustParseAddrPort("192.0.2.1:1234")}}
}

func miniredisStore(t *testing.T) (*redis.Client, *redisStore) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return client, newRedisStore(client, labLabels, labFence)
}

// redisClockStore runs each call of shunpike's store suite with Redis time at
// the call's now: it sets miniredis time to now and moves every TTL by the
// forward step, so the suite's clock and Redis time agree. A step back moves no
// TTL. One fixture uses one redisClockStore.
type redisClockStore struct {
	*redisStore
	mr   *miniredis.Miniredis
	mu   sync.Mutex
	last time.Time
}

func (s *redisClockStore) at(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.last.IsZero() && now.After(s.last) {
		s.mr.FastForward(now.Sub(s.last))
	}
	s.mr.SetTime(now)
	s.last = now
}

func (s *redisClockStore) PutDevice(ctx context.Context, d server.Device, maxPerAccount int, now time.Time) (bool, error) {
	s.at(now)
	return s.redisStore.PutDevice(ctx, d, maxPerAccount, now)
}

func (s *redisClockStore) Device(ctx context.Context, ref server.DeviceRef, now time.Time) (server.Device, error) {
	s.at(now)
	return s.redisStore.Device(ctx, ref, now)
}

func (s *redisClockStore) DeviceByNodeKey(ctx context.Context, k protocol.NodeKey, now time.Time) (server.Device, error) {
	s.at(now)
	return s.redisStore.DeviceByNodeKey(ctx, k, now)
}

func (s *redisClockStore) ListDevices(ctx context.Context, account server.AccountID, now time.Time) ([]server.Device, error) {
	s.at(now)
	return s.redisStore.ListDevices(ctx, account, now)
}

func (s *redisClockStore) PutRegistration(ctx context.Context, ref server.DeviceRef, reg protocol.Registration, presenceExpires, now time.Time) error {
	s.at(now)
	return s.redisStore.PutRegistration(ctx, ref, reg, presenceExpires, now)
}

func (s *redisClockStore) PutHost(ctx context.Context, h server.HostEntry, now time.Time) error {
	s.at(now)
	return s.redisStore.PutHost(ctx, h, now)
}

func (s *redisClockStore) Hosts(ctx context.Context, now time.Time) ([]server.HostEntry, error) {
	s.at(now)
	return s.redisStore.Hosts(ctx, now)
}

func (s *redisClockStore) PutConfirmation(ctx context.Context, hostLabel string, ref server.DeviceRef, c *protocol.Confirmation, expires, now time.Time) error {
	s.at(now)
	return s.redisStore.PutConfirmation(ctx, hostLabel, ref, c, expires, now)
}

func (s *redisClockStore) Confirmations(ctx context.Context, ref server.DeviceRef, now time.Time) (map[string]protocol.Confirmation, error) {
	s.at(now)
	return s.redisStore.Confirmations(ctx, ref, now)
}

func TestRedisStoreConformance(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	storetest.Run(t, func(t *testing.T) server.Store {
		mr.FlushAll()
		seedLease(t, client, labFence)
		return &redisClockStore{redisStore: newRedisStore(client, labLabels, labFence), mr: mr}
	})
	runConditionalStoreConformance(t, func(t *testing.T) CoordinationStore {
		mr.FlushAll()
		// Unset miniredis time follows the wall clock; the cases run at labNow.
		mr.SetTime(labNow)
		seedLease(t, client, labFence)
		return newRedisStore(client, labLabels, labFence)
	}, redisConditionalHooks)
}

// TestRedisFencedWritesNeedTheLease: host and confirmation writes, and the host
// withdrawal, go through only while the engine lease holds the store's fence.
func TestRedisFencedWritesNeedTheLease(t *testing.T) {
	ref := server.DeviceRef{Account: "1", Device: "tv"}
	host := func(disco byte) server.HostEntry {
		return server.HostEntry{Label: "api", NodeKey: protocol.NodeKey{8}, DiscoKey: protocol.DiscoKey{disco},
			Endpoints: []netip.AddrPort{netip.MustParseAddrPort("192.0.2.8:41641")}, PresenceExpires: labNow.Add(time.Minute)}
	}
	conf := func(disco byte) *protocol.Confirmation {
		return &protocol.Confirmation{Peer: protocol.NodeKey{1}, DiscoKey: protocol.DiscoKey{disco}, Endpoint: netip.MustParseAddrPort("192.0.2.1:1234")}
	}
	// fixture writes a host entry and a confirmation under the lease, then
	// leaves the lease as lease ("" deletes it).
	fixture := func(t *testing.T, lease string) (*redis.Client, *redisStore) {
		t.Helper()
		client, store := miniredisStore(t)
		seedLease(t, client, labFence)
		if err := store.PutHost(t.Context(), host(1), labNow); err != nil {
			t.Fatal(err)
		}
		if err := store.PutConfirmation(t.Context(), "api", ref, conf(1), labNow.Add(time.Minute), labNow); err != nil {
			t.Fatal(err)
		}
		if lease == "" {
			if err := client.Del(t.Context(), engineLeaseKey).Err(); err != nil {
				t.Fatal(err)
			}
		} else {
			seedLease(t, client, lease)
		}
		return client, store
	}
	raw := func(t *testing.T, client *redis.Client) map[string]string {
		t.Helper()
		got := make(map[string]string)
		for _, key := range []string{hostKey("api"), confKey("api", ref)} {
			v, err := client.Get(t.Context(), key).Result()
			if err != nil && !errors.Is(err, redis.Nil) {
				t.Fatal(err)
			}
			got[key] = v
		}
		return got
	}
	writes := map[string]func(ctx context.Context, store *redisStore) error{
		"PutHost": func(ctx context.Context, store *redisStore) error { return store.PutHost(ctx, host(2), labNow) },
		"PutConfirmation set": func(ctx context.Context, store *redisStore) error {
			return store.PutConfirmation(ctx, "api", ref, conf(2), labNow.Add(time.Minute), labNow)
		},
		"PutConfirmation clear": func(ctx context.Context, store *redisStore) error {
			return store.PutConfirmation(ctx, "api", ref, nil, time.Time{}, labNow)
		},
		"DeleteHost": func(ctx context.Context, store *redisStore) error { return store.DeleteHost(ctx, "api") },
	}
	for _, lease := range []struct{ name, value string }{{"lease unset", ""}, {"lease held by another process", "other-replica:id"}} {
		for name, write := range writes {
			t.Run(lease.name+"/"+name, func(t *testing.T) {
				client, store := fixture(t, lease.value)
				before := raw(t, client)
				if err := write(t.Context(), store); !errors.Is(err, errNotLeaseHolder) {
					t.Fatalf("%s error = %v, want errNotLeaseHolder", name, err)
				}
				if after := raw(t, client); !maps.Equal(after, before) {
					t.Fatalf("%s refused but changed the keys: %q, want %q", name, after, before)
				}
			})
		}
	}
	for name, write := range writes {
		t.Run("lease held by this process/"+name, func(t *testing.T) {
			client, store := fixture(t, labFence)
			before := raw(t, client)
			if err := write(t.Context(), store); err != nil {
				t.Fatalf("%s under the lease: %v", name, err)
			}
			if after := raw(t, client); maps.Equal(after, before) {
				t.Fatalf("%s under the lease left the keys as they were: %q", name, after)
			}
		})
	}
	t.Run("a predecessor's host withdrawal leaves the successor's entries", func(t *testing.T) {
		client, successor := miniredisStore(t)
		predecessor := newRedisStore(client, labLabels, "predecessor:id")
		seedLease(t, client, labFence)
		if err := successor.PutHost(t.Context(), host(2), labNow); err != nil {
			t.Fatal(err)
		}
		if err := successor.PutConfirmation(t.Context(), "api", ref, conf(2), labNow.Add(time.Minute), labNow); err != nil {
			t.Fatal(err)
		}
		if err := predecessor.DeleteHost(t.Context(), "api"); !errors.Is(err, errNotLeaseHolder) {
			t.Fatalf("predecessor DeleteHost = %v, want errNotLeaseHolder", err)
		}
		hosts, err := successor.Hosts(t.Context(), labNow)
		if err != nil || len(hosts) != 1 || hosts[0].DiscoKey != host(2).DiscoKey {
			t.Fatalf("hosts after the predecessor's withdrawal = %+v, %v; want the successor's", hosts, err)
		}
		confs, err := successor.Confirmations(t.Context(), ref, labNow)
		if err != nil || confs["api"] != *conf(2) {
			t.Fatalf("confirmations after the predecessor's withdrawal = %+v, %v; want the successor's", confs, err)
		}
	})
}
