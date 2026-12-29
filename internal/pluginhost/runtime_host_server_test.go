package pluginhost_test

import (
	"context"
	"strings"
	"testing"

	"google.golang.org/protobuf/types/known/structpb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/pluginhost"
)

type fakeHub struct {
	calls []events.Envelope
}

func (f *fakeHub) Publish(_ context.Context, env events.Envelope) error {
	f.calls = append(f.calls, env)
	return nil
}

type fakeLibLister struct{ libs []pluginhost.LibraryRecord }

func (f *fakeLibLister) ListLibraries(_ context.Context, _ string) ([]pluginhost.LibraryRecord, error) {
	return f.libs, nil
}

func TestRuntimeHostServer_PublishEvent_AutoPrefixesAndPublishes(t *testing.T) {
	hub := &fakeHub{}
	srv := pluginhost.NewRuntimeHostServer(hub, &fakeLibLister{}, "silo.example")

	payload, _ := structpb.NewStruct(map[string]any{"foo": "bar"})
	_, err := srv.PublishEvent(context.Background(), &pluginv1.PublishEventRequest{
		EventName: "approved",
		Payload:   payload,
	})
	if err != nil {
		t.Fatalf("PublishEvent: %v", err)
	}
	if len(hub.calls) != 1 {
		t.Fatalf("hub calls = %d, want 1", len(hub.calls))
	}
	got := hub.calls[0]
	if got.Channel != events.ChannelPlugins {
		t.Errorf("channel = %q, want %q", got.Channel, events.ChannelPlugins)
	}
	if got.Event != "plugin.silo.example.approved" {
		t.Errorf("event = %q, want %q", got.Event, "plugin.silo.example.approved")
	}
}

// A plugin must not get a second allowance by switching to targeted publishes.
func TestRuntimeHostServer_PublishEventToInstallation_SharesRateLimit(t *testing.T) {
	hub := &fakeHub{}
	srv := pluginhost.NewRuntimeHostServerWithRate(hub, &fakeLibLister{}, "silo.example", 1)

	if _, err := srv.PublishEvent(context.Background(), &pluginv1.PublishEventRequest{EventName: "approved"}); err != nil {
		t.Fatalf("PublishEvent: %v", err)
	}
	_, err := srv.PublishEventToInstallation(context.Background(), &pluginv1.PublishEventToInstallationRequest{
		TargetInstallationId: 7,
		EventName:            "approved",
	})
	if err == nil || !strings.Contains(err.Error(), "rate limit exceeded") {
		t.Fatalf("err = %v, want rate limit exceeded", err)
	}
	if len(hub.calls) != 1 {
		t.Errorf("hub.calls = %d, want 1", len(hub.calls))
	}
}
