package watchsync

import (
	"testing"
)

func TestPluginProviderKey(t *testing.T) {
	for _, tc := range []struct {
		name         string
		pluginID     string
		capabilityID string
		siloManaged  bool
		want         string
	}{
		{name: "first-party Simkl keeps the built-in key", pluginID: "silo.watchprovider.simkl", capabilityID: "simkl", siloManaged: true, want: "simkl"},
		{name: "first-party ID from another repository", pluginID: "silo.watchprovider.simkl", capabilityID: "simkl", want: "plugin:3:simkl"},
		{name: "unknown capability of a first-party plugin", pluginID: "silo.watchprovider.simkl", capabilityID: "other", siloManaged: true, want: "plugin:3:other"},
		{name: "third-party plugin", pluginID: "silo.watchprovider.floppy", capabilityID: "floppy", siloManaged: true, want: "plugin:3:floppy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := PluginProviderKey(3, tc.pluginID, tc.capabilityID, tc.siloManaged); got != tc.want {
				t.Fatalf("PluginProviderKey() = %q, want %q", got, tc.want)
			}
		})
	}
}
