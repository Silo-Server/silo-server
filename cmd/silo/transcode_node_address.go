package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/url"
	"runtime"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/nodepairing"
	"github.com/Silo-Server/silo-server/internal/nodepool"
)

// How often a node checks and reports its own address: every 10 seconds
// while its pairing waits for the core to reach it (a firewall prompt the
// user has to answer, say), on a change seen within a minute, and every 10
// minutes regardless.
const (
	addressPendingInterval = 10 * time.Second
	addressCheckInterval   = time.Minute
	addressResendInterval  = 10 * time.Minute
)

// reportNodeAddress reports this node's own address to the core until ctx
// ends: the local address of its route to the core, which is its LAN address
// on a LAN and its tailnet address over Tailscale. It runs on a Mac, where
// nodes are paired; elsewhere the address a container sees for itself would
// mislead, and those nodes keep the URL their administrator set. Each answer's
// state goes to onState, which health reports to the Silo Node app.
func reportNodeAddress(ctx context.Context, client *nodecontrol.Client, listen string, onState func(state, reason string)) {
	if runtime.GOOS != "darwin" {
		return
	}
	_, port, err := net.SplitHostPort(listen)
	if err != nil || port == "" {
		return
	}
	var last, lastReason string
	var lastSent time.Time
	pending := true
	for {
		address, err := ownAddress(ctx, client.CoreURL(), port)
		if err != nil {
			slog.DebugContext(ctx, "this node's address is not known yet", "component", "transcodenode", "error", err)
		} else if pending || address != last || time.Since(lastSent) >= addressResendInterval {
			state, err := client.ReportAddress(ctx, address)
			switch {
			case err == nil:
				onState(state.State, state.Reason)
				if state.Reason != "" && state.Reason != lastReason {
					slog.WarnContext(ctx, "the main server has not reached this node yet", "component", "transcodenode",
						"address", address, "reason", nodepairing.FailureMessage(state.Reason))
				}
				lastReason = state.Reason
				last, lastSent = address, time.Now()
				pending = pairingPending(state.State)
			case nodecontrol.Status(err) == 404:
				// A server without the route (one not upgraded yet in a
				// rolling upgrade) or a deleted row: try again after the
				// usual resend interval, or sooner if the address changes.
				slog.DebugContext(ctx, "the main server has no address route for this node", "component", "transcodenode")
				last, lastSent, pending = address, time.Now(), false
			default:
				slog.DebugContext(ctx, "address report failed", "component", "transcodenode", "error", err)
			}
		}
		interval := addressCheckInterval
		if pending {
			interval = addressPendingInterval
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

// pairingPending reports a pairing state the node should keep reporting
// often for: the core has not reached it yet.
func pairingPending(state string) bool {
	switch state {
	case nodepool.PairingPending, nodepool.PairingRedeemed, nodepool.PairingFailed:
		return true
	default:
		return false
	}
}

// ownAddress is http://<address>:<port> for this node as seen from its route
// to the core: the local address a UDP "connection" to the core's host picks,
// preferring IPv4. A core on loopback is Docker Desktop on this Mac, whose
// containers reach the Mac at host.docker.internal.
func ownAddress(ctx context.Context, coreURL, port string) (string, error) {
	u, err := url.Parse(coreURL)
	if err != nil {
		return "", err
	}
	host := u.Hostname()
	if loopbackHost(host) {
		return "http://" + net.JoinHostPort(nodepool.DockerHostName, port), nil
	}
	corePort := u.Port()
	if corePort == "" {
		corePort = "443"
	}
	// A UDP "connection" sends nothing; it only picks the route.
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "udp4", net.JoinHostPort(host, corePort))
	if err != nil {
		conn, err = dialer.DialContext(ctx, "udp", net.JoinHostPort(host, corePort))
	}
	if err != nil {
		return "", err
	}
	defer func() { _ = conn.Close() }()
	local, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok || local.IP == nil || local.IP.IsUnspecified() {
		return "", errors.New("no local address toward the main server")
	}
	return "http://" + net.JoinHostPort(local.IP.String(), port), nil
}
