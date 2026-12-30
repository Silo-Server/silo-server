package pluginhost

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	sdkruntime "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"
)

type idleClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *idleClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *idleClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// makeTestClient returns a client on a connection that never dials.
func makeTestClient(t *testing.T) *Client {
	t.Helper()
	conn, err := grpc.NewClient("passthrough:///bufnet", grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return newClient(0, sdkruntime.NewClient(conn), &pluginv1.PluginManifest{}, 0)
}

const (
	testIdlePeriod     = 15 * time.Minute
	testIdleCapability = "/silo.plugin.v1.MetadataProvider/Search"
)

// idleTestHost returns a host mapping one instance with no process behind it.
func idleTestHost(t *testing.T, clock *idleClock, installationID int) (*Host, *instance) {
	t.Helper()
	host := NewHost(Config{IdleStopAfter: testIdlePeriod})
	host.now = clock.Now
	inst := &instance{
		client:         makeTestClient(t),
		activity:       newActivity(clock.Now),
		installationID: installationID,
	}
	host.instances[installationID] = inst
	return host, inst
}

func TestStopIfIdleKeepsABusyInstance(t *testing.T) {
	clock := &idleClock{now: time.Unix(1000, 0)}
	host, inst := idleTestHost(t, clock, 7)

	inCall := make(chan struct{})
	release := make(chan struct{})
	invoker := func(context.Context, string, any, any, *grpc.ClientConn, ...grpc.CallOption) error {
		close(inCall)
		<-release
		return nil
	}
	done := make(chan error, 1)
	go func() {
		done <- inst.activity.unaryClient(context.Background(), testIdleCapability, nil, nil, nil, invoker)
	}()
	<-inCall

	clock.Advance(4 * testIdlePeriod)
	if host.stopIfIdle(context.Background(), 7, inst) {
		t.Fatal("stopped an instance with a call in flight")
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("call: %v", err)
	}
	// The idle period counts from the end of the call, not its start.
	if host.stopIfIdle(context.Background(), 7, inst) {
		t.Fatal("stopped as soon as a long call returned")
	}
	clock.Advance(testIdlePeriod)
	if !host.stopIfIdle(context.Background(), 7, inst) {
		t.Fatal("did not stop once idle after the call")
	}
}

func TestIdleActivitySources(t *testing.T) {
	noop := func(context.Context, string, any, any, *grpc.ClientConn, ...grpc.CallOption) error { return nil }
	tests := []struct {
		name     string
		use      func(t *testing.T, host *Host, inst *instance)
		wantIdle bool
	}{
		{name: "nothing", use: func(*testing.T, *Host, *instance) {}, wantIdle: true},
		{name: "capability call", use: func(t *testing.T, _ *Host, inst *instance) {
			if err := inst.activity.unaryClient(context.Background(), testIdleCapability, nil, nil, nil, noop); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "host callback", use: func(t *testing.T, _ *Host, inst *instance) {
			handler := func(context.Context, any) (any, error) { return struct{}{}, nil }
			if _, err := inst.activity.unaryServer(context.Background(), nil, &grpc.UnaryServerInfo{}, handler); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "client lookup", use: func(t *testing.T, host *Host, _ *instance) {
			if _, err := host.Client(7); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "health probe", wantIdle: true, use: func(t *testing.T, _ *Host, inst *instance) {
			if err := inst.activity.unaryClient(context.Background(), "/grpc.health.v1.Health/Check", nil, nil, nil, noop); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "status read", wantIdle: true, use: func(t *testing.T, host *Host, _ *instance) {
			if !host.Running(7) {
				t.Fatal("Running = false for a mapped instance")
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clock := &idleClock{now: time.Unix(1000, 0)}
			host, inst := idleTestHost(t, clock, 7)
			clock.Advance(testIdlePeriod - time.Second)
			tt.use(t, host, inst)
			clock.Advance(time.Second)
			if got := host.stopIfIdle(context.Background(), 7, inst); got != tt.wantIdle {
				t.Fatalf("stopped = %v, want %v", got, tt.wantIdle)
			}
		})
	}
}

// A caller that looks the client up while the idle watcher runs either keeps
// the instance alive or is told to start a new one. It is never handed a
// client whose process the watcher then stops.
func TestStopIfIdleRacingClientLookup(t *testing.T) {
	for range 300 {
		clock := &idleClock{now: time.Unix(1000, 0)}
		host, inst := idleTestHost(t, clock, 7)
		clock.Advance(testIdlePeriod)

		const callers = 4
		var found atomic.Int32
		var stopped atomic.Bool
		release := make(chan struct{})
		var wg sync.WaitGroup
		for range callers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-release
				if _, err := host.Client(7); err == nil {
					found.Add(1)
				} else if !errors.Is(err, ErrClientNotFound) {
					t.Errorf("Client = %v", err)
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-release
			stopped.Store(host.stopIfIdle(context.Background(), 7, inst))
		}()
		close(release)
		wg.Wait()

		if stopped.Load() && found.Load() != 0 {
			t.Fatalf("instance stopped after %d callers were handed its client", found.Load())
		}
		if !stopped.Load() && found.Load() != callers {
			t.Fatalf("instance kept but only %d of %d callers found it", found.Load(), callers)
		}
	}
}
