package nodepairing

import (
	"encoding/json"
	"testing"

	"github.com/Silo-Server/silo-server/internal/nodepool"
)

// A Mac is confirmed only when its VideoToolbox probe passed: redeeming
// configures videotoolbox, and detection reports a configured backend as
// resolved even when its probe fails.
func TestVideoToolboxVerified(t *testing.T) {
	for _, tc := range []struct {
		name         string
		capabilities string
		want         bool
	}{
		{"probe passed", `{"resolved":"videotoolbox","detected_backends":[{"backend":"videotoolbox","verified":true}]}`, true},
		{"configured but the probe failed", `{"resolved":"videotoolbox","detected_backends":[{"backend":"videotoolbox","verified":false,"reason":"probe failed"}]}`, false},
		{"no report", ``, false},
	} {
		if got := videoToolboxVerified(json.RawMessage(tc.capabilities)); got != tc.want {
			t.Errorf("%s: videoToolboxVerified = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// An unconfirmed pairing confirms a node at the URL it is pinned to now, so
// an administrator's URL set before the check wins over the pairing's own.
func TestPinnedCheckTarget(t *testing.T) {
	placeholder := nodepool.PlaceholderURL("ab", 8100)
	custom := &nodepool.Pairing{AddressMode: nodepool.AddressModePinned, PinnedURL: "http://192.0.2.20:8100"}
	automatic := &nodepool.Pairing{AddressMode: nodepool.AddressModeAutomatic}
	for _, tc := range []struct {
		name    string
		pairing *nodepool.Pairing
		seen    nodepool.NodeAddress
		want    string
	}{
		{"custom pairing on its placeholder", custom, nodepool.NodeAddress{Mode: nodepool.AddressModePinned, URL: placeholder}, "http://192.0.2.20:8100"},
		{"custom pairing an administrator moved", custom, nodepool.NodeAddress{Mode: nodepool.AddressModePinned, URL: "http://192.0.2.30:8100"}, "http://192.0.2.30:8100"},
		{"automatic pairing an administrator pinned", automatic, nodepool.NodeAddress{Mode: nodepool.AddressModePinned, URL: "http://192.0.2.30:8100"}, "http://192.0.2.30:8100"},
		{"automatic pairing on its placeholder", automatic, nodepool.NodeAddress{Mode: nodepool.AddressModeAutomatic, URL: placeholder}, ""},
		{"automatic pairing at an address it reported", automatic, nodepool.NodeAddress{Mode: nodepool.AddressModeAutomatic, URL: "http://192.0.2.40:8100"}, ""},
		{"automatic pairing whose node declares its URL", automatic, nodepool.NodeAddress{Mode: nodepool.AddressModeAutomatic, URL: "http://192.0.2.50:8100", EnvManagedURL: true}, "http://192.0.2.50:8100"},
	} {
		if got := pinnedCheckTarget(tc.pairing, tc.seen); got != tc.want {
			t.Errorf("%s: pinnedCheckTarget = %q, want %q", tc.name, got, tc.want)
		}
	}
}
