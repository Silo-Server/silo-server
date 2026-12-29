package nodeconfig

import (
	"context"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
)

// testJWTSecret is the signing secret every settings fixture carries: the
// watcher refuses a snapshot without one.
const testJWTSecret = "watcher-test-secret"

// A config without auth.jwt_secret would let anyone sign stream tokens the
// node then honors. The first load must fail rather than start the node, and a
// reload must keep the last config that had a secret.
func TestReloadRefusesConfigWithoutJWTSecret(t *testing.T) {
	w := &Watcher{}
	var changes int
	w.OnChange(func(_, _ *config.Config) { changes++ })

	snapshot := map[string]string{"server.log_level": "info"}
	w.fetchSettingsFn = func(context.Context) (map[string]string, error) { return snapshot, nil }

	if err := w.reload(t.Context()); !errors.Is(err, ErrNoJWTSecret) {
		t.Fatalf("first load without a secret: error = %v, want ErrNoJWTSecret", err)
	}
	if w.Config() != nil || changes != 0 {
		t.Fatalf("first load without a secret published config %v (%d callbacks)", w.Config(), changes)
	}

	snapshot = map[string]string{"auth.jwt_secret": testJWTSecret, "server.log_level": "info"}
	if err := w.reload(t.Context()); err != nil {
		t.Fatalf("load with a secret: %v", err)
	}
	valid := w.Config()

	for _, secret := range []string{"", "  \t"} {
		snapshot = map[string]string{"auth.jwt_secret": secret, "server.log_level": "debug"}
		if err := w.reload(t.Context()); !errors.Is(err, ErrNoJWTSecret) {
			t.Errorf("reload with secret %q: error = %v, want ErrNoJWTSecret", secret, err)
		}
		if got := w.Config(); got != valid || got.Auth.JWTSecret != testJWTSecret {
			t.Errorf("reload with secret %q replaced the last valid config", secret)
		}
	}
	if changes != 1 {
		t.Errorf("OnChange calls = %d, want 1 (only the valid load)", changes)
	}
}
