package handlers

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/netaccess"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// PlaybackProbeRedirect chooses client egress with the playback routing policy.
// The discovery URL stays stable; each download gets a fresh short-lived token.
// device is the caller's X-Silo-Device-Id and transport the media_transport the
// probe asked for; a direct_only device is never sent to a proxy. The probe
// token names the device, so the proxy can send its receipt.
func (h *PlaybackHandler) PlaybackProbeRedirect(ctx context.Context, user int, size int, device, transport string) (string, error) {
	ctx = h.withDirectProbeV3(ctx, user, device, transport)
	path := netaccess.PathFromContext(ctx)
	direct := directMediaFromContext(ctx)
	servesProbes, someLack := h.proxyTransportFeatureEligibilityV3(ctx, playback.TransportFeatureBandwidthProbeV1)
	if d := directRequestFromContext(ctx); d != nil && d.enrolled {
		// An enrolled device must send back a receipt, so a proxy that sends none
		// never serves its probe.
		withReceipts, someLackReceipts := h.proxyTransportFeatureEligibilityV3(ctx, playback.TransportFeatureConnectionReceiptV1)
		probes := servesProbes
		servesProbes = func(n *nodepool.Node) bool { return probes(n) && withReceipts(n) }
		someLack = someLack || someLackReceipts
	}
	// The probe token is bound to the proxy's stream_nodes row, so a proxy
	// with no row id is treated as one that serves no probes: a token it could
	// not be bound to would let any proxy serve it.
	unbindable := false
	advertised := servesProbes
	servesProbes = func(n *nodepool.Node) bool {
		if !advertised(n) {
			return false
		}
		if n.ID <= 0 {
			unbindable = true
			return false
		}
		return true
	}
	planner := noderouting.AdaptSessionPlanner(h.NodePlanner)
	id := "probe-" + uuid.NewString()
	if releaser, ok := planner.(interface{ ReleaseSession(string) }); ok {
		defer releaser.ReleaseSession(id)
	}
	resolve := func(eligible func(*nodepool.Node) bool) (noderouting.Decision, error) {
		return resolveRouteV3(ctx, planner, noderouting.ResolveRequest{Request: noderouting.Request{
			Workload: noderouting.WorkloadDirectPlay, Delivery: noderouting.DeliveryDirect, Policy: h.playbackRoutingPolicyForContextV3(ctx), ProxyAllowed: h.JWTSecret != "",
		}, SessionID: id, ProxyEligible: nodepool.MediaReachableVia(path, direct, eligible)})
	}
	decision, err := resolve(servesProbes)
	if err != nil || !decision.Selected() {
		return "", playbackOperationError(http.StatusServiceUnavailable, "dependency_unavailable", "No media path is available for a connection speed test")
	}
	someLack = someLack || unbindable
	if decision.Plan.ProxyNode == nil {
		// Do not fall back to API measurement merely because the media proxies
		// predate probes. That would measure a path playback will not use.
		if someLack {
			older, err := resolve(func(n *nodepool.Node) bool { return !servesProbes(n) })
			if err == nil && older.Plan.ProxyNode != nil {
				return "", playbackOperationError(http.StatusServiceUnavailable, "dependency_unavailable", "The selected media proxy does not support connection speed tests")
			}
		}
		return "", nil
	}
	// The probe's reservation id is its session id: an Ed25519 token names
	// one session, and an HS256 token never needed one, so older proxies
	// ignore it.
	token, err := auth.SignStreamTokenFor(h.StreamTokens, h.JWTSecret, decision.Plan.ProxyNode, streamtoken.Claims{
		SessionID:  id,
		PlayMethod: streamtoken.PlayMethodBandwidthProbe, UserID: user, ProbeDevice: connectionDeviceV3(device),
		ProxyNodeID: decision.Plan.ProxyNode.ID,
	}, 2*time.Minute)
	if err != nil {
		// No current signing keys, or no usable key for this proxy's row.
		// Playback then falls back to this server too (buildProxyManifestURL,
		// identityStreamURLV3), so this server is the path to measure, unless
		// the policy keeps direct play on proxies and playback is refused.
		if h.playbackRoutingPolicyForContextV3(ctx).DirectPlayEgress == config.PlaybackEgressProxyOnly {
			slog.WarnContext(ctx, "could not sign a proxy connection speed test token", "proxy_node_id", decision.Plan.ProxyNode.ID, "error", err)
			return "", playbackOperationError(http.StatusServiceUnavailable, "dependency_unavailable", "The selected media proxy cannot be used for a connection speed test right now")
		}
		slog.WarnContext(ctx, "could not sign a proxy connection speed test token; measuring this server", "proxy_node_id", decision.Plan.ProxyNode.ID, "error", err)
		return "", nil
	}
	return fmt.Sprintf("%s/stream/bandwidth-probe/%s?size=%d", decision.Plan.ProxyNode.MediaURLFor(path, direct), token, size), nil
}
