package noderecipe

import (
	"context"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// The two key spaces share one implementation, so nothing but the prefix may
// distinguish them: a proxy grant must never resolve a node recipe, and the
// transcode node's reconstruct lookup must never resolve a grant.
func TestProxyGrantStoreIsolatesItsKeySpace(t *testing.T) {
	grants := NewProxyGrantStore(nil, 0)
	if got := grants.key("abc"); got != "silo:proxygrant:abc" {
		t.Fatalf("proxy grant key(abc) = %q, want silo:proxygrant:abc", got)
	}
	if grants.key("abc") == NewStore(nil, 0).key("abc") {
		t.Fatal("proxy grants and node recipes share a key")
	}
	if grants.ttl != DefaultTTL {
		t.Fatalf("proxy grant ttl = %v, want %v", grants.ttl, DefaultTTL)
	}
	sessions := NewSessionRecipeStore(nil, 0)
	if got := sessions.key("abc"); got != "silo:sessionrecipe:abc" {
		t.Fatalf("session recipe key(abc) = %q, want silo:sessionrecipe:abc", got)
	}
	if sessions.key("abc") == grants.key("abc") || sessions.key("abc") == NewStore(nil, 0).key("abc") {
		t.Fatal("session recipes share a key with another key space")
	}
}

// The session-recipe reader must tell a Redis outage from a missing session:
// answering an outage as "gone" makes a client tear its playback down. Get
// keeps failing closed for the node and proxy readers.
func TestLookupReportsAnUnreachableRedis(t *testing.T) {
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", DialTimeout: 200 * time.Millisecond, DialerRetries: 1, MaxRetries: -1})
	t.Cleanup(func() { _ = client.Close() })
	store := NewSessionRecipeStore(client, time.Minute)

	if card, ok, err := store.Lookup(context.Background(), "sid"); err == nil || ok || card != nil {
		t.Fatalf("Lookup against unreachable Redis = (%v, %v, %v), want an error", card, ok, err)
	}
	if card, ok := store.Get(context.Background(), "sid"); ok || card != nil {
		t.Fatalf("Get against unreachable Redis = (%v, %v), want a miss", card, ok)
	}
}
