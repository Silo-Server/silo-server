package pluginhost

import (
	"context"
	"errors"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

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
	claimedManual := declares("requests")
	claimedManual.PluginId = "silo.requests.manual"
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
		"manual owner":    {claimedManual, 7, false},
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

type failingServices struct{ err error }

func (f failingServices) GetLibraryFacts(context.Context, requestsystem.Owner, *pluginv1.GetLibraryFactsRequest) (*pluginv1.GetLibraryFactsResponse, error) {
	return nil, f.err
}

func (f failingServices) NotifyRequest(context.Context, requestsystem.Owner, *pluginv1.NotifyRequestRequest) error {
	return f.err
}

// A plugin can tell its own mistakes from a server fault, and learns nothing
// about the fault.
func TestRequestHostErrorCodes(t *testing.T) {
	valid := &pluginv1.NotifyRequestRequest{RecordId: "1", Audience: "requester", Kind: "other", Text: "x", DedupeKey: "1"}
	serve := func(err error) *RequestSystemHostServer {
		return NewRequestSystemHostServer(RequestServices{RequestLibrary: failingServices{err}, RequestNotifier: failingServices{err}}, requestsystem.Owner{}, nil)
	}
	facts := func(s *RequestSystemHostServer, account string) error {
		_, err := s.GetLibraryFacts(t.Context(), &pluginv1.GetLibraryFactsRequest{AccountId: account})
		return err
	}
	notify := func(s *RequestSystemHostServer, req *pluginv1.NotifyRequestRequest) error {
		_, err := s.NotifyRequest(t.Context(), req)
		return err
	}
	records := NewRequestSystemHostServer(&requestsystem.Store{}, requestsystem.Owner{}, nil)
	for name, tc := range map[string]struct {
		err  error
		want codes.Code
	}{
		"facts, plugin's mistake":  {facts(serve(nil), "1"), codes.InvalidArgument},
		"facts, server fault":      {facts(serve(errors.New("secret")), ""), codes.Internal},
		"facts, not configured":    {facts(records, ""), codes.Unimplemented},
		"notice, plugin's mistake": {notify(serve(nil), &pluginv1.NotifyRequestRequest{}), codes.InvalidArgument},
		"notice, no such record":   {notify(serve(requestsystem.ErrRecordNotFound), valid), codes.NotFound},
		"notice, server fault":     {notify(serve(errors.New("secret")), valid), codes.Internal},
		"notice, sent":             {notify(serve(nil), valid), codes.OK},
		"notice, not configured":   {notify(records, valid), codes.Unimplemented},
	} {
		if code := status.Code(tc.err); code != tc.want {
			t.Errorf("%s: %v, want %v", name, tc.err, tc.want)
		}
	}
}
