package metadata

import (
	"context"
	"maps"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// earlyDetails is an enrichment provider's details lookup that runs while the
// providers ahead of it in the chain are asked.
type earlyDetails struct {
	tmdbID   string
	stop     context.CancelFunc
	done     chan struct{}
	result   *MetadataResult
	err      error
	panicked any
}

// startEarlyDetails starts the details lookup of every enrichment provider in
// chain that combines lookups, or returns nil while the title's TMDB ID isn't
// known. MDBList waits a quarter of a second for the lookups of other workers,
// and otherwise each match waited for that after everything else. Every version
// that declares a bulk_lookup_limit looks a title up by its TMDB ID when it has
// one, so the IDs other providers add don't change what it asks or answers.
func startEarlyDetails(ctx context.Context, chain []Provider, req MetadataRequest) map[*PluginProvider]*earlyDetails {
	tmdbID := req.ProviderIDs["tmdb"]
	if tmdbID == "" {
		return nil
	}
	started := make(map[*PluginProvider]*earlyDetails)
	req.ProviderIDs = maps.Clone(req.ProviderIDs)
	for _, p := range chain {
		plugin, ok := p.(*PluginProvider)
		if !ok || plugin.bulkLookupLimit == 0 || !slices.Contains(plugin.lookupProviderIDs, "tmdb") {
			continue
		}
		lookupCtx, stop := context.WithCancel(ctx)
		early := &earlyDetails{tmdbID: tmdbID, stop: stop, done: make(chan struct{})}
		started[plugin] = early
		go func() {
			defer close(early.done)
			defer func() { early.panicked = recover() }()
			early.result, early.err = plugin.GetMetadata(lookupCtx, req)
		}()
	}
	return started
}

// orAsk returns the early answer once it is there. It asks mp now when no early
// lookup was started, when the TMDB ID it used has since been rejected, and when
// ctx has ended, so that a run that is out of time fails at mp as before.
func (e *earlyDetails) orAsk(ctx context.Context, mp MetadataProvider, req MetadataRequest) (*MetadataResult, error) {
	if e == nil {
		return mp.GetMetadata(ctx, req)
	}
	if req.ProviderIDs["tmdb"] != e.tmdbID || ctx.Err() != nil {
		e.stop()
		return mp.GetMetadata(ctx, req)
	}
	<-e.done
	if e.panicked != nil {
		panic(e.panicked)
	}
	if status.Code(e.err) == codes.ResourceExhausted {
		// The pause for a spent quota may have ended since. While it lasts, the
		// plugin answers without a request.
		return mp.GetMetadata(ctx, req)
	}
	return e.result, e.err
}
