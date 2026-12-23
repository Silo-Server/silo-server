package directconn

import (
	"context"
	"log/slog"
	"sync"

	"github.com/darthShadow/shunpike/engine"
)

type memorySettings struct {
	mu     sync.Mutex
	values map[string]string
}

func (m *memorySettings) GetAll(context.Context) (map[string]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]string, len(m.values))
	for k, v := range m.values {
		out[k] = v
	}
	return out, nil
}
func (m *memorySettings) set(k, v string) { m.mu.Lock(); defer m.mu.Unlock(); m.values[k] = v }
func testConfig(store *memorySettings) Config {
	return Config{Settings: store, Logger: slog.New(slog.DiscardHandler),
		Capabilities: func(context.Context, *slog.Logger) (engine.CapabilityReport, error) {
			return engine.CapabilityReport{Platform: "linux"}, nil
		},
		NAT: func(context.Context, *slog.Logger, []string) (engine.NATReport, error) {
			return engine.NATReport{}, nil
		},
		PortMap: func(context.Context, *slog.Logger) (engine.PortMappingReport, error) {
			return engine.PortMappingReport{}, nil
		},
	}
}
