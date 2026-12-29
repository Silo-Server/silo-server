package handlers

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

type countingCollectionOwners struct{ calls []string }

func (c *countingCollectionOwners) OwnerFilter(_ context.Context, _ int, owner string) (catalog.AccessFilter, error) {
	c.calls = append(c.calls, owner)
	return catalog.AccessFilter{}, nil
}
