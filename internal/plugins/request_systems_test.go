package plugins

import (
	"context"
	"errors"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/pluginhost"
)

type savedConfigs struct {
	fakeServiceConfigStore
	saved []*RuntimeConfig
}

func (s *savedConfigs) ListGlobalConfigs(context.Context, int) ([]*RuntimeConfig, error) {
	return s.saved, nil
}

type configuredPlugin struct {
	*fakePluginClient
	got []*pluginv1.ConfigEntry
	err error
}

func (p *configuredPlugin) Configure(_ context.Context, config []*pluginv1.ConfigEntry) error {
	p.got = config
	return p.err
}

// A plugin's settings page changes the process that serves it. The processes
// of other servers get the saved settings, without being started for them.
func TestSendSettings(t *testing.T) {
	plugin := &configuredPlugin{}
	host := &fakeServiceHost{clientErr: pluginhost.ErrClientNotFound}
	svc := &Service{host: host, configs: &savedConfigs{saved: []*RuntimeConfig{{Key: "server", Value: map[string]any{"url": "http://radarr"}}}}}

	if sent, err := svc.SendSettings(t.Context(), 7); sent || err != nil || len(host.started) != 0 {
		t.Fatalf("a plugin that is not running: sent %v, %v, starts %d", sent, err, len(host.started))
	}
	host.clientResult, host.clientErr = plugin, nil
	if sent, err := svc.SendSettings(t.Context(), 7); !sent || err != nil {
		t.Fatalf("sent %v, %v", sent, err)
	}
	if len(plugin.got) != 1 || plugin.got[0].GetKey() != "server" || plugin.got[0].GetValue().AsMap()["url"] != "http://radarr" {
		t.Fatalf("the plugin got %v", plugin.got)
	}
	plugin.err = errors.New("it did not answer")
	if sent, err := svc.SendSettings(t.Context(), 7); sent || !errors.Is(err, plugin.err) {
		t.Fatalf("a plugin that fails: sent %v, %v", sent, err)
	}

	// While the plugin is being started, nobody can say yet that it does not run.
	plugin.got, host.clientErr = nil, pluginhost.ErrClientNotFound
	lock := svc.runtimeLock(7)
	lock.Lock()
	defer lock.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if sent, err := svc.SendSettings(ctx, 7); sent || !errors.Is(err, context.DeadlineExceeded) || plugin.got != nil {
		t.Fatalf("beside a start: sent %v, %v, the plugin got %v", sent, err, plugin.got)
	}
}
