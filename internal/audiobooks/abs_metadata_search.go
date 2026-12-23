package audiobooks

import (
	"context"
	"fmt"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/metadata"
)

// ABSMetadataSearch answers the Audiobookshelf search routes with the
// metadata providers the audiobook enricher matches books with: every
// search-capable provider in an audiobook library's chain, in chain order,
// or the server's audiobook providers when there is no audiobook library.
type ABSMetadataSearch struct {
	Enricher *Enricher
}

var _ abs.MetadataSearcher = ABSMetadataSearch{}

// searchProviders resolves the providers, each once.
func (s ABSMetadataSearch) searchProviders(ctx context.Context) ([]metadata.SearchProvider, error) {
	e := s.Enricher
	if e == nil || e.pool == nil || (e.chainRepo == nil && e.resolveProviders == nil) {
		return nil, nil
	}
	rows, err := e.pool.Query(ctx, `SELECT id FROM media_folders WHERE type IN ('audiobooks', 'audiobook') ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("abs metadata search: list audiobook libraries: %w", err)
	}
	var folders []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("abs metadata search: scan library: %w", err)
		}
		folders = append(folders, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("abs metadata search: list audiobook libraries: %w", err)
	}
	if len(folders) == 0 {
		folders = []int{0}
	}
	var out []metadata.SearchProvider
	seen := map[string]bool{}
	for _, folder := range folders {
		chain, err := e.resolveChain(ctx, folder)
		if err != nil {
			return nil, err
		}
		for _, p := range chain {
			sp, ok := p.(metadata.SearchProvider)
			if !ok || seen[p.Slug()] {
				continue
			}
			seen[p.Slug()] = true
			out = append(out, sp)
		}
	}
	return out, nil
}

// BookProviders lists the providers by slug and name.
func (s ABSMetadataSearch) BookProviders(ctx context.Context) ([]abs.MetadataProviderInfo, error) {
	providers, err := s.searchProviders(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]abs.MetadataProviderInfo, 0, len(providers))
	for _, p := range providers {
		out = append(out, abs.MetadataProviderInfo{Slug: p.Slug(), Name: p.Name()})
	}
	return out, nil
}

// SearchBooks searches the provider with slug as the enricher does, by title
// and author.
func (s ABSMetadataSearch) SearchBooks(ctx context.Context, slug, title, author string) ([]abs.BookMatch, error) {
	providers, err := s.searchProviders(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range providers {
		if p.Slug() != slug {
			continue
		}
		results, err := p.Search(ctx, metadata.SearchQuery{Title: title, Author: author, ContentType: audiobookItemType})
		if err != nil {
			return nil, err
		}
		out := make([]abs.BookMatch, 0, len(results))
		for _, r := range results {
			out = append(out, abs.BookMatch{
				Title:         r.Name,
				PublishedYear: r.Year,
				Description:   r.Overview,
				Cover:         r.ImageURL,
				ISBN:          r.ProviderIDs["isbn"],
				ASIN:          r.ProviderIDs["asin"],
			})
		}
		return out, nil
	}
	return nil, nil
}
