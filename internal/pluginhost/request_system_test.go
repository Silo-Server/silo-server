package pluginhost

import (
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/requestsystem"
)

// Which plugin instance gets request records, and whose: only an installation
// that declares request_system.v1 once, and only its own.
func TestRequestSystemServerFollowsTheManifest(t *testing.T) {
	declares := func(ids ...string) *pluginv1.PluginManifest {
		manifest := &pluginv1.PluginManifest{PluginId: "acme.requests", Capabilities: []*pluginv1.CapabilityDescriptor{
			{Type: "metadata_provider.v1", Id: "metadata"},
		}}
		for _, id := range ids {
			manifest.Capabilities = append(manifest.Capabilities, &pluginv1.CapabilityDescriptor{Type: RequestSystemCapability, Id: id})
		}
		return manifest
	}
	host := NewHost(Config{RequestRecords: &requestsystem.Store{}})
	for name, tc := range map[string]struct {
		manifest     *pluginv1.PluginManifest
		installation int
		served       bool
	}{
		"declared":        {declares("requests"), 7, true},
		"not declared":    {declares(), 7, false},
		"declared twice":  {declares("requests", "more"), 7, false},
		"config test run": {declares("requests"), -7, false},
	} {
		server := host.requestSystemServer(tc.manifest, tc.installation)
		if (server != nil) != tc.served {
			t.Errorf("%s: served = %v, want %v", name, server != nil, tc.served)
		}
		if want := (requestsystem.Owner{PluginID: "acme.requests", CapabilityID: "requests"}); server != nil && server.owner != want {
			t.Errorf("%s: owner = %+v, want %+v", name, server.owner, want)
		}
	}
}
