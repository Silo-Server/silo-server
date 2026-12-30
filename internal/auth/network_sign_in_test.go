package auth

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Silo-Server/silo-server/internal/netaccess"
)

// peerPlugin is a network identity auth plugin: it answers AuthenticatePeer
// from a fixed table of overlay peers and refuses every password.
type peerPlugin struct {
	mu    sync.Mutex
	peers map[string]*pluginv1.AuthenticateResponse
	asked []string
	err   error
	// deadline is the context deadline of the latest call; zero without one.
	deadline time.Time
	// entered, when set, receives each call, which then waits for release.
	entered chan struct{}
	release chan struct{}
}

func (p *peerPlugin) AuthenticatePeer(ctx context.Context, req *pluginv1.AuthenticatePeerRequest) (*pluginv1.AuthenticateResponse, error) {
	if p.entered != nil {
		p.entered <- struct{}{}
		<-p.release
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asked = append(p.asked, req.GetPeerAddress())
	p.deadline, _ = ctx.Deadline()
	if p.err != nil {
		return nil, p.err
	}
	if response, ok := p.peers[req.GetPeerAddress()]; ok {
		return response, nil
	}
	return &pluginv1.AuthenticateResponse{Denial: pluginv1.AuthDenial_AUTH_DENIAL_NOT_PERMITTED, DenialDetail: "unknown peer"}, nil
}

func (p *peerPlugin) askedCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.asked)
}

func (p *peerPlugin) Authenticate(context.Context, *pluginv1.AuthenticateRequest) (*pluginv1.AuthenticateResponse, error) {
	return &pluginv1.AuthenticateResponse{Denial: pluginv1.AuthDenial_AUTH_DENIAL_INVALID_CREDENTIALS}, nil
}

func (p *peerPlugin) InitAuthorize(context.Context, *pluginv1.InitAuthorizeRequest) (*pluginv1.InitAuthorizeResponse, error) {
	return nil, status.Error(codes.Unimplemented, "network only")
}

func (p *peerPlugin) ExchangeCode(context.Context, *pluginv1.ExchangeCodeRequest) (*pluginv1.AuthenticateResponse, error) {
	return nil, status.Error(codes.Unimplemented, "network only")
}

// overlayContext is a request context that came through installationID's
// overlay listener from peer.
func overlayContext(ctx context.Context, installationID int, peer string) context.Context {
	return netaccess.WithPath(ctx, netaccess.Path{Provider: "tailscale", InstallationID: installationID, Peer: netip.MustParseAddr(peer)})
}

func networkProviderSource(installationID int, provider *PluginProvider) staticProviderSource {
	return staticProviderSource{{
		Info:     LoginProviderInfo{ID: PluginProviderID(installationID, "tailscale"), DisplayName: "Tailscale", Mode: ProviderModeNetwork, InstallationID: installationID},
		Provider: provider,
	}}
}

func TestRequestPeer(t *testing.T) {
	ctx := t.Context()
	if peer, err := requestPeer(overlayContext(ctx, 5, "100.64.0.7"), 5); err != nil || peer != netip.MustParseAddr("100.64.0.7") {
		t.Fatalf("overlay peer = %v, %v", peer, err)
	}
	for name, c := range map[string]context.Context{
		"default path":         ctx,
		"another installation": overlayContext(ctx, 6, "100.64.0.7"),
		"overlay without peer": netaccess.WithPath(ctx, netaccess.Path{Provider: "tailscale", InstallationID: 5}),
		"provider name only":   netaccess.WithPath(ctx, netaccess.Path{Provider: "tailscale", Peer: netip.MustParseAddr("100.64.0.7")}),
	} {
		if _, err := requestPeer(c, 5); !errors.Is(err, ErrNetworkIdentityRequired) {
			t.Fatalf("%s: err = %v, want ErrNetworkIdentityRequired", name, err)
		}
	}
	if _, err := requestPeer(overlayContext(ctx, 5, "100.64.0.7"), 0); !errors.Is(err, ErrNetworkIdentityRequired) {
		t.Fatalf("installation 0: err = %v", err)
	}
}

// A plugin that answers AuthenticatePeer with neither a response nor an
// error vouches for nobody; sign-in refuses it instead of panicking.
func TestNetworkSignInRefusesEmptyPeerAnswer(t *testing.T) {
	plugin := &peerPlugin{peers: map[string]*pluginv1.AuthenticateResponse{"100.64.0.7": nil}}
	provider := NewPluginProviderWithClientFactory(PluginProviderConfig{InstallationID: 5, CapabilityID: "tailscale"},
		nil, nil, func(context.Context) (pluginAuthClient, error) { return plugin, nil })
	svc := NewService(nil, nil, nil, nil, nil, nil, nil)
	svc.SetPluginProviderSource(networkProviderSource(5, provider))
	if _, err := svc.NetworkSignIn(overlayContext(t.Context(), 5, "100.64.0.7"), NetworkSignInInput{InstallationID: 5}); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("err = %v, want ErrInvalidCredentials", err)
	}
}
