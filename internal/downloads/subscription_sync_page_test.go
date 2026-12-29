package downloads

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

type syncEpisodePager struct {
	EpisodeResolver
	rows         []*models.Episode
	more         bool
	calls, limit int
}

func (p *syncEpisodePager) ListSeasons(context.Context, string) ([]catalog.SeasonSummary, error) {
	var seasons []catalog.SeasonSummary
	for _, ep := range p.rows {
		seasons = append(seasons, catalog.SeasonSummary{SeasonNumber: ep.SeasonNumber})
	}
	return seasons, nil
}

func (p *syncEpisodePager) ListDownloadEpisodesPage(_ context.Context, _ string, _ *int, _ *catalog.EpisodePagePosition, limit int) ([]*models.Episode, bool, error) {
	p.calls++
	p.limit = limit
	return p.rows, p.more, nil
}
func (p *syncEpisodePager) ListBySeries(context.Context, string) ([]*models.Episode, error) {
	p.calls++
	return p.rows, nil
}

type syncAccess struct{ err error }

func (a *syncAccess) EnsureAccessible(context.Context, string, catalog.AccessFilter) error {
	return a.err
}

func (a *syncAccess) EnsureAccessibleIDs(_ context.Context, ids []string, _ catalog.AccessFilter) (map[string]bool, error) {
	if a.err != nil {
		return nil, a.err
	}
	allowed := make(map[string]bool, len(ids))
	for _, id := range ids {
		allowed[id] = true
	}
	return allowed, nil
}
