package pluginhost

import (
	"time"

	"github.com/hashicorp/go-plugin"

	sdkruntime "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"
)

const (
	DefaultHealthCheckInterval   = 30 * time.Second
	DefaultHealthFailureLimit    = 3
	DefaultExitCheckInterval     = time.Second
	DefaultMetadataTimeout       = 30 * time.Second
	DefaultMarkerProviderTimeout = 30 * time.Second
	DefaultAnalyzerTimeout       = 5 * time.Minute
	DefaultControlTimeout        = 10 * time.Second
	// DefaultScanSourceTimeout covers a single PollChanges call. Most scan
	// sources return quickly, but filesystem-backed sources may need a longer
	// bounded window for an initial baseline; cooperative plugins should still
	// checkpoint progress and return before this deadline.
	DefaultScanSourceTimeout         = 5 * time.Minute
	DefaultEventTimeout              = 10 * time.Second
	DefaultAuthTimeout               = 10 * time.Second
	DefaultRouteTimeout              = 10 * time.Second
	DefaultConfigurationCheckTimeout = 20 * time.Second
	// Watch-sync providers may resolve cold external metadata before applying
	// an event. Bound that work without cutting off valid slow provider calls.
	DefaultWatchSyncTimeout = 2 * time.Minute
	// DefaultRequestRouterTimeout bounds a single request_router RPC.
	// Fulfillment hits remote arr instances, so allow generous headroom.
	DefaultRequestRouterTimeout = 60 * time.Second
	// DefaultIssueTrackerTimeout bounds a single issue_tracker RPC; the SDK
	// documents it to plugin authors (docs/issue-tracker.md).
	DefaultIssueTrackerTimeout = 30 * time.Second
	// DefaultNetworkAccessTimeout bounds one network access provider RPC.
	// Connect returns the state reached so far and continues enrollment in
	// the background, so an admin request never waits longer than this per
	// host, matching the node force-reload acknowledgement window.
	DefaultNetworkAccessTimeout = 10 * time.Second
)

func HandshakeConfig() plugin.HandshakeConfig {
	return sdkruntime.HandshakeConfig()
}
