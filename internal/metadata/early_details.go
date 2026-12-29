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

// earlyDetailsCapability is the provider startEarlyDetails asks ahead of its turn.
const earlyDetailsCapability = "mdblist"

// startEarlyDetails starts MDBList's details lookup if chain has it. MDBList
// waits a quarter of a second for the lookups of other workers, and otherwise
// each match waited for that after everything else.
//
// The request lacks the IDs the other providers still add, such as the IMDb ID.
// That is right only for a provider known to use the TMDB ID whenever it has
// one, which nothing in a manifest says: every MDBList version that declares a
// bulk_lookup_limit does, and other plugins with the same declaration prefer the
// IMDb ID. Everyone else is asked in turn.
func startEarlyDetails(ctx context.Context, chain []Provider, req MetadataRequest) map[*PluginProvider]*earlyDetails {
	tmdbID := req.ProviderIDs["tmdb"]
	started := make(map[*PluginProvider]*earlyDetails)
	req.ProviderIDs = maps.Clone(req.ProviderIDs)
	for _, p := range chain {
		plugin, ok := p.(*PluginProvider)
		if !ok || plugin.capabilityID != earlyDetailsCapability || plugin.bulkLookupLimit == 0 || !slices.Contains(plugin.lookupProviderIDs, "tmdb") {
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

// onlyTMDBID reports whether a TMDB ID is all that identifies a title. With a
// TVDB or IMDb ID as well, a match whose TMDB ID is rejected goes on with that
// one and needs a lookup of its own, which an early one may have used up.
func onlyTMDBID(ids map[string]string) bool {
	known := canonicalIdentityProviderIDs(ids)
	return len(known) == 1 && known["tmdb"] != ""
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
