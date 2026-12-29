package nodepool

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/netaccess"
)

func TestClientReachableVia(t *testing.T) {
	reachable := &Node{ID: 1, URL: "http://lan-1", NetworkAccess: netaccess.NodeNetworkAccess{"tailscale": {State: netaccess.StateConnected, Origin: "https://p1.ts.net"}}}
	lanOnly := &Node{ID: 2, URL: "http://lan-2"}
	tailnet := netaccess.Path{Provider: "tailscale"}

	if got := ClientReachableVia(netaccess.Path{}, nil); got != nil {
		t.Fatal("default path with no base predicate must stay nil so planners accept any healthy proxy")
	}
	calls := 0
	base := func(n *Node) bool { calls++; return n.ID == 2 }
	wrapped := ClientReachableVia(tailnet, base)
	if wrapped(reachable) {
		t.Fatal("base rejected the reachable proxy but the wrapper accepted it")
	}
	if wrapped(lanOnly) {
		t.Fatal("a LAN-only proxy passed on a provider path")
	}
	if wrapped(nil) {
		t.Fatal("nil node accepted")
	}
	if calls != 1 {
		t.Fatalf("base predicate ran %d times, want once (only for the reachable proxy)", calls)
	}
	if !ClientReachableVia(tailnet, nil)(reachable) {
		t.Fatal("reachable proxy rejected with no base predicate")
	}
	if got := ClientReachableVia(netaccess.Path{}, base); got == nil || !got(lanOnly) {
		t.Fatal("default path must hand back the base predicate unchanged")
	}
}
