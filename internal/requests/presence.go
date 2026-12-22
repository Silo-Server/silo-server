package requests

import (
	"context"
	"log/slog"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

type PresenceCandidate struct {
	TMDBID int
	TVDBID *int
	IMDbID string
}

type PresenceMatch struct {
	Available       bool
	ContentID       string
	MatchedProvider string
}

type PresenceResolver interface {
	Lookup(ctx context.Context, mediaType MediaType, candidates []PresenceCandidate) (map[int]PresenceMatch, error)
}

type presenceItemLookup interface {
	LookupExternalIDs(ctx context.Context, mediaType string, candidates []catalog.ExternalIDLookupCandidate) ([]catalog.ExternalIDMatchRow, error)
}

type tmdbBackfiller interface {
	AttachTMDBID(ctx context.Context, contentID, itemType string, tmdbID int) error
}

type CatalogPresence struct {
	items        presenceItemLookup
	seasons      seasonLookup
	tmdbBackfill tmdbBackfiller
}

type seasonLookup interface {
	SeriesSeasonAvailability(ctx context.Context, seriesContentIDs []string, filter catalog.AccessFilter) (map[string]map[int]catalog.SeasonAvailability, error)
}

func NewCatalogPresence(items *catalog.ItemRepository, providerIDs ...*catalog.ProviderIDRepository) *CatalogPresence {
	var itemLookup presenceItemLookup
	var seasons seasonLookup
	if items != nil {
		itemLookup = items
		seasons = items
	}
	var backfill tmdbBackfiller
	if len(providerIDs) > 0 && providerIDs[0] != nil {
		backfill = providerIDs[0]
	}
	return &CatalogPresence{items: itemLookup, seasons: seasons, tmdbBackfill: backfill}
}

// SeasonAvailability implements SeasonPresenceResolver. Once a season has
// aired episodes, only those count as present, so an episode that arrived
// ahead of its air date cannot stand in for a missing aired one.
func (p *CatalogPresence) SeasonAvailability(ctx context.Context, seriesContentIDs []string) (map[string]map[int]SeasonCounts, error) {
	if p == nil || p.seasons == nil {
		return nil, nil
	}
	// Media-request presence is server-wide: count every enabled library, not
	// a single viewer's allowlist.
	bySeries, err := p.seasons.SeriesSeasonAvailability(ctx, seriesContentIDs, catalog.AccessFilter{})
	if err != nil {
		return nil, err
	}
	out := make(map[string]map[int]SeasonCounts, len(bySeries))
	for series, rows := range bySeries {
		counts := make(map[int]SeasonCounts, len(rows))
		for season, row := range rows {
			have := row.Have
			if row.Aired > 0 {
				have = row.HaveAired
			}
			counts[season] = SeasonCounts{Aired: row.Aired, Upcoming: row.Upcoming, Have: have}
		}
		out[series] = counts
	}
	return out, nil
}

func (p *CatalogPresence) Lookup(ctx context.Context, mediaType MediaType, candidates []PresenceCandidate) (map[int]PresenceMatch, error) {
	if p == nil || p.items == nil {
		return map[int]PresenceMatch{}, nil
	}
	return p.lookup(ctx, mediaType, candidates, p.items.LookupExternalIDs)
}

// LookupWithoutTMDBID is Lookup among the library titles that have no TMDB
// ID of their own (see TitlesWithoutTMDBID). A title holding another TMDB ID
// never matches, even when it shares a candidate's TVDB ID.
func (p *CatalogPresence) LookupWithoutTMDBID(ctx context.Context, mediaType MediaType, candidates []PresenceCandidate) (map[int]PresenceMatch, error) {
	if p == nil {
		return map[int]PresenceMatch{}, nil
	}
	lister, ok := p.items.(presenceGapLister)
	if !ok {
		return map[int]PresenceMatch{}, nil
	}
	return p.lookup(ctx, mediaType, candidates, lister.LookupExternalIDsWithoutTMDBID)
}

func (p *CatalogPresence) lookup(
	ctx context.Context,
	mediaType MediaType,
	candidates []PresenceCandidate,
	find func(context.Context, string, []catalog.ExternalIDLookupCandidate) ([]catalog.ExternalIDMatchRow, error),
) (map[int]PresenceMatch, error) {
	out := map[int]PresenceMatch{}
	if len(candidates) == 0 {
		return out, nil
	}

	lookupCandidates := make([]catalog.ExternalIDLookupCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate.TMDBID <= 0 {
			continue
		}
		row := catalog.ExternalIDLookupCandidate{
			TMDBID: strconv.Itoa(candidate.TMDBID),
			IMDbID: strings.TrimSpace(candidate.IMDbID),
		}
		if candidate.TVDBID != nil && *candidate.TVDBID > 0 {
			row.TVDBID = strconv.Itoa(*candidate.TVDBID)
		}
		lookupCandidates = append(lookupCandidates, row)
	}
	if len(lookupCandidates) == 0 {
		return out, nil
	}

	rows, err := find(ctx, string(mediaType), lookupCandidates)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		id, err := strconv.Atoi(row.QueryTMDBID)
		if err != nil || id <= 0 {
			continue
		}
		out[id] = PresenceMatch{
			Available:       true,
			ContentID:       row.MediaID,
			MatchedProvider: row.MatchedProvider,
		}
		if row.MatchedProvider != "tmdb" && p.tmdbBackfill != nil && presenceBackfillAllowed(ctx) {
			if err := p.tmdbBackfill.AttachTMDBID(ctx, row.MediaID, string(mediaType), id); err != nil {
				slog.WarnContext(ctx, "requests: failed to backfill tmdb id from presence lookup", "component", "requests",
					"content_id", row.MediaID,
					"media_type", mediaType,
					"tmdb_id", id,
					"matched_provider", row.MatchedProvider,
					"error", err)
			}
		}
	}
	return out, nil
}

// presenceGapLister lists and looks up the catalog titles known by IMDb or
// TVDB ID but not by TMDB ID. *catalog.ItemRepository satisfies it.
type presenceGapLister interface {
	TitlesWithoutTMDBID(ctx context.Context, itemType string, limit int) ([]catalog.TitleWithoutTMDBID, error)
	TitlesWithoutTMDBIDSharing(ctx context.Context, itemType string, imdbIDs, tvdbIDs []string) ([]catalog.TitleWithoutTMDBID, error)
	LookupExternalIDsWithoutTMDBID(ctx context.Context, mediaType string, candidates []catalog.ExternalIDLookupCandidate) ([]catalog.ExternalIDMatchRow, error)
}

// TitlesWithoutTMDBID returns up to limit library titles of mediaType that a
// TMDB ID cannot match, because they have none.
func (p *CatalogPresence) TitlesWithoutTMDBID(ctx context.Context, mediaType MediaType, limit int) ([]catalog.TitleWithoutTMDBID, error) {
	if p == nil {
		return nil, nil
	}
	lister, ok := p.items.(presenceGapLister)
	if !ok {
		return nil, nil
	}
	return lister.TitlesWithoutTMDBID(ctx, string(mediaType), limit)
}

// TitlesWithoutTMDBIDSharing returns the TitlesWithoutTMDBID titles known by
// an IMDb or TVDB ID of any candidate.
func (p *CatalogPresence) TitlesWithoutTMDBIDSharing(ctx context.Context, mediaType MediaType, candidates []PresenceCandidate) ([]catalog.TitleWithoutTMDBID, error) {
	if p == nil {
		return nil, nil
	}
	lister, ok := p.items.(presenceGapLister)
	if !ok {
		return nil, nil
	}
	var imdbIDs, tvdbIDs []string
	for _, candidate := range candidates {
		if candidate.IMDbID != "" {
			imdbIDs = append(imdbIDs, candidate.IMDbID)
		}
		if candidate.TVDBID != nil {
			tvdbIDs = append(tvdbIDs, strconv.Itoa(*candidate.TVDBID))
		}
	}
	if len(imdbIDs) == 0 && len(tvdbIDs) == 0 {
		return nil, nil
	}
	return lister.TitlesWithoutTMDBIDSharing(ctx, string(mediaType), imdbIDs, tvdbIDs)
}

func (p *CatalogPresence) LookupTMDB(ctx context.Context, mediaType MediaType, tmdbIDs []int) (map[int]bool, error) {
	candidates := make([]PresenceCandidate, 0, len(tmdbIDs))
	for _, id := range tmdbIDs {
		if id > 0 {
			candidates = append(candidates, PresenceCandidate{TMDBID: id})
		}
	}
	matches, err := p.Lookup(ctx, mediaType, candidates)
	if err != nil {
		return nil, err
	}
	out := map[int]bool{}
	for id, match := range matches {
		out[id] = match.Available
	}
	return out, nil
}
