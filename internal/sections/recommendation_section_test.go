package sections

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/recommendations"
)

// poolReader answers every section read with fixed rows and records the
// library scope Because You Watched was asked for. The For You and taste
// match rows have rowType and rowLabel when set. The For You fill is fill,
// read fillReads times, failing with fillError when set.
type poolReader struct {
	pool              []recommendations.ScoredItem
	anchor            string
	scopes            [][]int
	readError         error
	rowType, rowLabel string
	fill              []recommendations.ScoredItem
	fillReads         int
	fillError         error
}

func (p *poolReader) row(label string) *recommendations.ForYouRow {
	if p.rowLabel != "" {
		label = p.rowLabel
	}
	return &recommendations.ForYouRow{Type: p.rowType, Label: label, Items: p.pool}
}

func (p *poolReader) SectionForYouMain(context.Context, int, string, catalog.AccessFilter) (*recommendations.ForYouRow, error) {
	if p.readError != nil {
		return nil, p.readError
	}
	return p.row(recommendations.ForYouLabel), nil
}

func (p *poolReader) SectionForYouFill(context.Context, int, string, catalog.AccessFilter) ([]recommendations.ScoredItem, error) {
	p.fillReads++
	return p.fill, p.fillError
}

func (p *poolReader) SectionBecauseYouWatched(_ context.Context, _ int, _, _ string, libraryIDs []int, _ catalog.AccessFilter) ([]recommendations.ScoredItem, string, error) {
	p.scopes = append(p.scopes, libraryIDs)
	return p.pool, p.anchor, p.readError
}

func (p *poolReader) SectionSimilarUsersLiked(context.Context, int, string, catalog.AccessFilter) ([]recommendations.ScoredItem, error) {
	return p.pool, p.readError
}

func (p *poolReader) SectionTasteMatchRow(context.Context, int, string, string, catalog.AccessFilter) (*recommendations.ForYouRow, error) {
	if p.readError != nil {
		return nil, p.readError
	}
	return p.row(""), nil
}
