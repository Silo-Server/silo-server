package bookenrich

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"strings"

	"github.com/Silo-Server/silo-server/internal/metadata"
)

// Lookup is one item to find in the provider chain.
type Lookup struct {
	ContentID   string
	Title       string
	Author      string
	Year        int
	Language    string
	ProviderIDs map[string]string

	// SearchTitle and SearchAuthor are what providers are searched for.
	// Candidates are still checked against Title, which keeps the volume.
	SearchTitle  string
	SearchAuthor string
	// NoAuthorTitle is the title an item without an author must match.
	NoAuthorTitle string
	// SkipSearch fetches by the item's provider IDs only.
	SkipSearch bool
}

// Result is what the provider chain knows about an item. Its metadata carries
// the provider IDs that were admitted, never nil.
type Result struct {
	Metadata *metadata.MetadataResult
	// ProviderErrors are the providers that failed. They are not fatal, so the
	// caller can tell "providers answered, no match" from "providers were
	// unreachable".
	ProviderErrors []error
	// AuthorMismatch reports that a provider contradicted the item's author,
	// which fails the whole item closed.
	AuthorMismatch bool
}

// Find queries every provider in the chain and accumulates IDs and metadata.
// When owner is non-nil, a provider ID already claimed by a different item is
// skipped: distinct books that resolve to the same provider work (e.g. two
// series volumes searched as the bare series name) must not steal each other's
// identity, which would mis-tag the loser and violate the
// (provider, provider_id, item_type) uniqueness constraint on persist.
func (k Kind) Find(ctx context.Context, item Lookup, providers []metadata.Provider, owner metadata.ProviderIDOwnerLookup) Result {
	ids := k.FilterProviderIDs(item.ProviderIDs)
	if ids == nil {
		ids = map[string]string{}
	}
	var res Result
	if !item.SkipSearch {
		res.ProviderErrors = k.search(ctx, item, providers, owner, ids)
	}
	res.Metadata = &metadata.MetadataResult{ProviderIDs: ids}
	for _, provider := range providers {
		source, ok := provider.(metadata.MetadataProvider)
		if !ok {
			continue
		}
		mismatch, err := k.fetch(ctx, item, provider.Slug(), source, owner, res.Metadata)
		if err != nil {
			res.ProviderErrors = append(res.ProviderErrors, err)
		}
		if mismatch {
			res.AuthorMismatch = true
			return res
		}
	}
	return res
}

// search adds the provider IDs of each provider's best candidate to ids, which
// later providers' searches then carry too.
func (k Kind) search(ctx context.Context, item Lookup, providers []metadata.Provider, owner metadata.ProviderIDOwnerLookup, ids map[string]string) (errs []error) {
	query := metadata.SearchQuery{
		Title:       item.SearchTitle,
		Author:      item.SearchAuthor,
		Year:        item.Year,
		ContentType: k.ContentType,
		ProviderIDs: ids,
		Language:    item.Language,
	}
	// The title the first accepting provider settled on; later providers must
	// agree with it before their IDs are merged in.
	var agreedTitle string
	for _, provider := range providers {
		source, ok := provider.(metadata.SearchProvider)
		if !ok {
			continue
		}
		log := slog.With("component", k.Component, "provider", provider.Slug(), "content_id", item.ContentID)
		results, err := source.Search(ctx, query)
		if err != nil {
			log.WarnContext(ctx, "book enrichment: search error", "error", err)
			errs = append(errs, fmt.Errorf("%s search: %w", provider.Slug(), err))
			continue
		}
		if len(results) == 0 {
			continue
		}
		admission, err := metadata.AdmitSearchMatch(ctx, metadata.SearchMatchAdmissionRequest{
			WantTitle:           item.Title,
			WantYear:            item.Year,
			Results:             results,
			AgreedTitle:         agreedTitle,
			ExistingProviderIDs: ids,
			Owner:               owner,
			ItemType:            k.ContentType,
			ContentID:           item.ContentID,
			NoAuthor:            strings.TrimSpace(item.Author) == "",
			NoAuthorTitle:       item.NoAuthorTitle,
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("%s candidate admission: %w", provider.Slug(), err))
			continue
		}
		k.logConflicts(ctx, item.ContentID, admission.Conflicts)

		switch admission.Status {
		case metadata.SearchMatchNoCredibleMatch:
			// Info, not Debug: during a backlog drain the rejection rate is
			// what separates "threshold too strict" from "providers answering
			// badly", and it cannot be read from a log level nobody enables.
			log.InfoContext(ctx, "book enrichment: no credible match", "title", item.Title, "candidates", len(results))
			continue
		case metadata.SearchMatchProviderDisagreement:
			log.WarnContext(ctx, "book enrichment: provider disagreement; skipping",
				"accepted_title", agreedTitle, "rejected_title", admission.MatchedTitle)
			continue
		case metadata.SearchMatchProviderIDConflict:
			log.WarnContext(ctx, "book enrichment: provider identity contradicts an existing ID; skipping")
			continue
		case metadata.SearchMatchNoUsableProviderIDs:
			continue
		}
		agreedTitle = admission.AgreedTitle
		maps.Copy(ids, admission.ProviderIDs)
		log.DebugContext(ctx, "book enrichment: search result", "matched_ids", ids)
	}
	return errs
}

// fetch fills the gaps in into from one provider. It reports a mismatch when
// the provider names a different author than the item has.
func (k Kind) fetch(ctx context.Context, item Lookup, slug string, source metadata.MetadataProvider, owner metadata.ProviderIDOwnerLookup, into *metadata.MetadataResult) (mismatch bool, err error) {
	log := slog.With("component", k.Component, "provider", slug, "content_id", item.ContentID)
	result, err := source.GetMetadata(ctx, metadata.MetadataRequest{
		ProviderIDs: k.FilterProviderIDs(into.ProviderIDs),
		ContentType: k.ContentType,
		Language:    item.Language,
	})
	if err != nil {
		log.WarnContext(ctx, "book enrichment: GetMetadata error", "error", err)
		return false, fmt.Errorf("%s metadata: %w", slug, err)
	}
	if result == nil || !result.HasMetadata {
		return false, nil
	}
	if !metadata.AuthorsAgree(item.Author, result.People) {
		log.InfoContext(ctx, "book enrichment: author mismatch; treating as no match", "title", item.Title, "item_author", item.Author)
		return true, nil
	}
	identity, err := metadata.AdmitProviderIDs(ctx, metadata.ProviderIDAdmissionRequest{
		CandidateProviderIDs: k.FilterProviderIDs(result.ProviderIDs),
		ExistingProviderIDs:  into.ProviderIDs,
		Owner:                owner,
		ItemType:             k.ContentType,
		ContentID:            item.ContentID,
	})
	if err != nil {
		return false, fmt.Errorf("%s metadata identity admission: %w", slug, err)
	}
	if identity.ContradictsExisting {
		log.WarnContext(ctx, "book enrichment: metadata identity contradicts an existing ID; skipping")
		return false, nil
	}
	k.logConflicts(ctx, item.ContentID, identity.Conflicts)

	admitted := *result
	admitted.ProviderIDs = identity.ProviderIDs
	metadata.MergeMetadata(&admitted, into, nil, metadata.MergeFillEmpty)
	// MergeMetadata does not propagate HasMetadata; without this a confident
	// match carrying only genres/authors/status/year (no cover, no overview)
	// would count as no match.
	into.HasMetadata = true
	log.DebugContext(ctx, "book enrichment: metadata received",
		"has_poster", result.PosterPath != "", "has_overview", result.Overview != "")
	return false, nil
}

func (k Kind) logConflicts(ctx context.Context, contentID string, conflicts []metadata.ProviderIDConflict) {
	for _, conflict := range conflicts {
		slog.InfoContext(ctx, "book enrichment: provider id already owned by another item; skipping", "component", k.Component,
			"provider", conflict.Provider,
			"provider_id", conflict.ProviderID,
			"content_id", contentID,
			"owned_by", conflict.OwnedBy,
		)
	}
}
