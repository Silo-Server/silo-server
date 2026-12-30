package requests

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/lang"
	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
	"github.com/Silo-Server/silo-server/internal/models"
)

// The active profile's metadata preference travels with the access scope.
// A library default or x-silo-original has no single language for a TMDB page.
func viewerLanguage(ctx context.Context) string {
	scope, _ := access.GetScope(ctx)
	tag := lang.TranslationTag(scope.PreferredMetadataLanguage)
	if tag == "en" {
		return "en-US"
	}
	return tag
}

type localizedTMDB interface {
	GetMediaDetailInLanguage(ctx context.Context, mediaType string, id int, language string) (*tmdb.MediaDetail, error)
	LocalizedCards(ctx context.Context, language string, cards []tmdb.MediaResult)
	CachedMediaCard(language, mediaType string, id int) (tmdb.MediaResult, bool)
}

// A Discover list is a shared snapshot. Localize only the visible cards,
// with one budget across all lists on the page.
func (s *Service) localizeLists(ctx context.Context, lists ...[]MediaResult) {
	client, ok := s.tmdb.(localizedTMDB)
	language := viewerLanguage(ctx)
	if !ok || language == "" || len(lists) == 0 {
		return
	}
	var cards []tmdb.MediaResult
	for _, list := range lists {
		for _, item := range list {
			cards = append(cards, tmdb.MediaResult{ID: item.TMDBID, MediaType: string(item.MediaType)})
		}
	}
	client.LocalizedCards(ctx, language, cards)
	for _, list := range lists {
		for i := range list {
			item, card := &list[i], cards[0]
			cards = cards[1:]
			item.Title = cmp.Or(strings.TrimSpace(card.Title), item.Title)
			item.Overview = cmp.Or(strings.TrimSpace(card.Overview), item.Overview)
			item.PosterPath = cmp.Or(tmdbImagePathOrEmpty(card.PosterPath), item.PosterPath)
			item.BackdropPath = cmp.Or(tmdbImagePathOrEmpty(card.BackdropPath), item.BackdropPath)
		}
	}
}

// Read the default detail first for the shared watchlist observer, season
// availability and fallback. Only presentation fields change for this viewer.
func (s *Service) localizedDetail(ctx context.Context, base *tmdb.MediaDetail) *tmdb.MediaDetail {
	client, ok := s.tmdb.(localizedTMDB)
	language := viewerLanguage(ctx)
	if !ok || language == "" || language == "en-US" {
		return base
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	local, err := client.GetMediaDetailInLanguage(ctx, base.MediaType, base.ID, language)
	if err != nil || local == nil || local.ID != base.ID {
		return base
	}
	out := *base
	out.Title = cmp.Or(strings.TrimSpace(local.Title), base.Title)
	out.Overview = cmp.Or(strings.TrimSpace(local.Overview), base.Overview)
	out.Tagline = cmp.Or(strings.TrimSpace(local.Tagline), base.Tagline)
	out.PosterPath = cmp.Or(tmdbImagePathOrEmpty(local.PosterPath), base.PosterPath)
	out.BackdropPath = cmp.Or(tmdbImagePathOrEmpty(local.BackdropPath), base.BackdropPath)
	if len(local.Genres) > 0 {
		out.Genres = local.Genres
	}
	if len(local.Recommendations) > 0 {
		out.Recommendations = local.Recommendations
	}
	if len(local.Seasons) > 0 {
		names := make(map[int]tmdb.SeasonSummary, len(local.Seasons))
		for _, season := range local.Seasons {
			names[season.Number] = season
		}
		out.Seasons = slices.Clone(base.Seasons)
		for i, season := range out.Seasons {
			translated := names[season.Number]
			out.Seasons[i].Name = cmp.Or(strings.TrimSpace(translated.Name), season.Name)
			out.Seasons[i].PosterPath = cmp.Or(tmdbImagePathOrEmpty(translated.PosterPath), season.PosterPath)
		}
	}
	return &out
}

// CatalogMetadata returns the viewer's visible, localized library items in
// one batch. Library presence alone is server-wide and grants no access.
type CatalogMetadata func(context.Context, access.Scope, []string) ([]*models.MediaItem, error)

func (s *Service) SetCatalogMetadata(read CatalogMetadata) { s.catalogMetadata = read }

func (s *Service) localizedRequest(ctx context.Context, row *Request) *Request {
	return s.localizedRequests(ctx, []*Request{row})[0]
}

// localizedRequests works on response copies. The stored title and IDs are
// shared by all profiles and used by the router, reconciliation and history.
func (s *Service) localizedRequests(ctx context.Context, rows []*Request) []*Request {
	scope, ok := access.GetScope(ctx)
	if !ok || scope.ProfileID == "" || len(rows) == 0 {
		return rows
	}
	out := slices.Clone(rows)
	cards := make([]tmdb.MediaResult, len(rows))
	byContent := make(map[string][]*Request)
	var ids []string
	for i, req := range rows {
		if req == nil {
			continue
		}
		row := *req
		out[i] = &row
		cards[i] = tmdb.MediaResult{ID: row.TMDBID, MediaType: string(row.MediaType)}
		if id := row.LibraryContentID; id != "" {
			if byContent[id] == nil {
				ids = append(ids, id)
			}
			byContent[id] = append(byContent[id], &row)
		}
	}
	if client, ok := s.tmdb.(localizedTMDB); ok {
		client.LocalizedCards(ctx, viewerLanguage(ctx), cards)
		for i, card := range cards {
			if row := out[i]; row != nil {
				row.Title = cmp.Or(strings.TrimSpace(card.Title), row.Title)
				row.Overview = cmp.Or(strings.TrimSpace(card.Overview), row.Overview)
				row.PosterPath = cmp.Or(tmdbImagePathOrEmpty(card.PosterPath), row.PosterPath)
				row.BackdropPath = cmp.Or(tmdbImagePathOrEmpty(card.BackdropPath), row.BackdropPath)
			}
		}
	}
	if len(ids) > 0 && s.catalogMetadata != nil {
		items, err := s.catalogMetadata(ctx, scope, ids)
		if err != nil {
			slog.WarnContext(ctx, "requests: reading localized library metadata", "error", err)
			return out
		}
		for _, item := range items {
			for _, row := range byContent[item.ContentID] {
				row.Title = cmp.Or(item.Title, row.Title)
				row.Overview = cmp.Or(item.Overview, row.Overview)
				// Stored artwork keys and signed URLs are not TMDB paths.
				row.PosterPath = cmp.Or(tmdbImagePathOrEmpty(item.PosterPath), row.PosterPath)
			}
		}
	}
	return out
}
