package plugins

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/netaccess"
	"github.com/Silo-Server/silo-server/internal/pluginhost"
)

// A closed resident gate keeps every resident stopped and names the reason
// in the admin status; opening it lets the next reconcile start them.
func TestResidentGateHoldsResidentsUntilItOpens(t *testing.T) {
	f := newResidentFixture(t, ResidentOptions{})
	ctx := context.Background()
	f.service.SetNetworkAccessStatusSink(f.broker)
	var mu sync.Mutex
	gateErr := errors.New("this proxy's stream_nodes row is not known yet")
	f.service.SetResidentGate(func(context.Context) error {
		mu.Lock()
		defer mu.Unlock()
		return gateErr
	})

	f.service.StartResidents(ctx)
	if _, ok := f.service.Residents().State(5); ok {
		t.Fatal("resident was tracked while the gate was closed")
	}
	if _, err := f.host.Client(5); !errors.Is(err, pluginhost.ErrClientNotFound) {
		t.Fatalf("resident started behind a closed gate: %v", err)
	}
	report, err := f.service.NetworkAccessStatus(ctx, "stub")
	if err != nil {
		t.Fatal(err)
	}
	if got := report.Hosts[0].Status; got.State != netaccess.StateUnavailable || got.Error != gateErr.Error() {
		t.Fatalf("status behind the gate = %+v", got)
	}

	mu.Lock()
	gateErr = nil
	mu.Unlock()
	f.service.OnLifecycleChange(ctx)
	waitState(t, f.service, 5, "running after the gate opened", running)
	if reason := f.service.Residents().GateError(); reason != "" {
		t.Fatalf("gate error after opening = %q", reason)
	}

	// Closing the gate again stops the resident.
	mu.Lock()
	gateErr = errors.New("row was deleted")
	mu.Unlock()
	f.service.OnLifecycleChange(ctx)
	deadline := time.Now().Add(30 * time.Second)
	for {
		_, tracked := f.service.Residents().State(5)
		_, clientErr := f.host.Client(5)
		if !tracked && errors.Is(clientErr, pluginhost.ErrClientNotFound) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("resident still running behind a re-closed gate (tracked=%v, client err=%v)", tracked, clientErr)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
