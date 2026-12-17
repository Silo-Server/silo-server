package api

import (
	"errors"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/downloads"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// proxyArtifactAuthority is the authority of POST
// self/proxy/artifact-missing: a proxy's report that a download artifact is
// gone from its origin node. The artifact's coordinates come from the
// client's download token, verified as this server minted it and bound to
// the calling proxy; the artifact manager requeues it. Without an artifact
// manager the route answers 501.
func (d Dependencies) proxyArtifactAuthority() nodecontrol.ProxyArtifactAuthority {
	if d.ArtifactManager == nil {
		return nil
	}
	return nodecontrol.NewProxyArtifactMisses(d.downloadTokenVerifier(), d.ArtifactManager)
}

// downloadTokenVerifier verifies the download tokens this server mints for a
// proxy, in either format: the token service's Verify, so a key-only proxy's
// Ed25519 token is accepted beside a database-mode proxy's HS256 one. It does
// not know the presenter; ProxyArtifactMisses compares the token's proxy
// with the authenticated one. Without the token service, HS256 under the live
// auth.jwt_secret.
func (d Dependencies) downloadTokenVerifier() streamtoken.Verifier {
	if d.StreamTokens != nil {
		return d.StreamTokens
	}
	return streamtoken.NewHMAC(func() string {
		if cfg := d.CurrentConfig(); cfg != nil {
			return cfg.Auth.JWTSecret
		}
		return ""
	})
}

// proxyBudgetAuthority is the authority of POST self/proxy/download-budget:
// a proxy's lease of download bytes. Its manager reserves from the same Redis
// buckets as every server's own transfers (SetSharedBudget with the client
// and settings the download service uses), so proxies and API servers share
// the server-wide and per-account budgets. Without Redis it reserves from
// in-process buckets of its own, which the proxies this server answers share
// with one another but not with this server's own transfers. Without the
// configuration the route answers 501.
func (d Dependencies) proxyBudgetAuthority() nodecontrol.ProxyBudgetAuthority {
	if d.Config == nil {
		return nil
	}
	manager := downloads.NewBandwidthManager(d.Config.Download.ServerBandwidthBPS, d.Config.Download.UserBandwidthBPS)
	if d.DB != nil {
		manager.SetSharedBudget(d.DownloadBandwidthRedis, downloads.BandwidthRates(d.DB))
	}
	return nodecontrol.NewProxyDownloadBudget(manager, downloads.BudgetLeaseValidity)
}

// wirePlaybackNodeAuth gives the playback handler the node credentials it
// works with: the keys it signs calls to transcode nodes with, the stream
// token service, and the proxy keys it checks a connection receipt a
// key-only proxy signed with (ProxyReceiptKeys). Without the key registry a
// proxy-signed receipt is refused; receipts under the shared secret are not
// affected.
func (d Dependencies) wirePlaybackNodeAuth(h *handlers.PlaybackHandler) {
	h.NodeKeys = d.NodeKeys
	h.StreamTokens = d.StreamTokens
	h.NodeReceiptKeys = d.ProxyReceiptKeys()
}

// errNoProxyReceiptKey refuses a receipt whose kid names a node that is not a
// proxy with a key this server can read.
var errNoProxyReceiptKey = errors.New("no key for the proxy the receipt names")

// ProxyReceiptKeys returns the key a connection receipt signed by proxy
// nodeID is checked with, for handlers.PlaybackHandler.NodeReceiptKeys: that
// proxy's own node key, never a transcode node's. A proxy whose key is not
// loaded yet gets one reload, bounded by the registry. Nil without the key
// registry, which refuses every receipt a proxy signed with its key.
func (d Dependencies) ProxyReceiptKeys() func(nodeID int) (string, error) {
	registry := d.NodeKeyRegistry
	if registry == nil {
		return nil
	}
	return func(nodeID int) (string, error) {
		key := registry.LoadedProxyKey(nodeID)
		if key == "" {
			key = registry.ReloadProxyKey(nodeID)
		}
		if key == "" {
			return "", errNoProxyReceiptKey
		}
		return key, nil
	}
}
