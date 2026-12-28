package streamlocation

import (
	"context"
	"fmt"
	"net"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/Silo-Server/silo-server/internal/clientip"
)

// localNetworks are the administrator's additions to the built-in private
// ranges. The list is process-wide so that every caller, including code
// without a request such as admin session events, gives one answer.
var localNetworks atomic.Pointer[[]*net.IPNet]

// reloadMu serializes ReloadLocalNetworks, so that an older delayed read
// cannot replace a newer list.
var reloadMu sync.Mutex

func inLocalNetworks(ip net.IP) bool {
	networks := localNetworks.Load()
	return networks != nil && slices.ContainsFunc(*networks, func(n *net.IPNet) bool { return n.Contains(ip) })
}

// SetLocalNetworks replaces the process's local networks with a
// clientip.SettingLocalNetworks value. An invalid value changes nothing.
func SetLocalNetworks(raw string) error {
	networks, err := clientip.ParseCIDRs(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", clientip.SettingLocalNetworks, err)
	}
	localNetworks.Store(&networks)
	return nil
}

// ReloadLocalNetworks applies the stored setting. A failed read or an invalid
// value keeps the last valid list.
func ReloadLocalNetworks(ctx context.Context, store clientip.SettingsStore) error {
	reloadMu.Lock()
	defer reloadMu.Unlock()
	raw, err := store.Get(ctx, clientip.SettingLocalNetworks)
	if err != nil {
		return fmt.Errorf("load local networks: %w", err)
	}
	return SetLocalNetworks(raw)
}
