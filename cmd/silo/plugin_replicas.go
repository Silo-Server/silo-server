package main

import (
	"context"
	"log/slog"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/plugins"
)

// warnOnMultipleAPIReplicas reads the registered process presence and logs
// the single-API constraint when another live replica is seen: network
// access providers keep their overlay node key under one shared "api" state
// scope, so two replicas would present one overlay identity from two
// machines. Best effort and never fatal; a Redis-less deployment cannot have
// a second replica reading the same state.
func warnOnMultipleAPIReplicas(ctx context.Context, presence *cache.APIReplicaPresence, service *plugins.Service) {
	if presence == nil || service == nil {
		return
	}
	providers, err := service.ListNetworkAccessProviders(ctx)
	if err != nil || len(providers) == 0 {
		return
	}
	count, err := presence.Count(ctx)
	if err != nil {
		slog.DebugContext(ctx, "api replica census unavailable", "component", "plugins", "error", err)
		return
	}
	if count > 1 {
		slog.WarnContext(ctx, "network access providers are installed and more than one API replica is live; they share one overlay identity under the api state scope, which phase one does not support — run a single API server or disable the providers",
			"component", "plugins", "replicas", count)
	}
}
