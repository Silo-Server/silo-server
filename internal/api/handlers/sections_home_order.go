package handlers

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/access"
)

// HomeSectionOrder answers a profile's Home sections in its order, the ones
// it hid included, as its section settings list them for that profile's own
// access (scope): what an On Now row on Home stands after (TVHomeRowsHandler).
func (h *SectionHandler) HomeSectionOrder(ctx context.Context, scope access.Scope) ([]HomeSectionPlace, error) {
	filter := accessFilterFromScope(scope, scope.UserID, scope.ProfileID, "")
	resolved, err := h.resolveProfileSectionSettings(ctx, scope.UserID, scope.ProfileID, adminSectionScopeHome, nil, filter)
	if err != nil {
		return nil, err
	}
	places := make([]HomeSectionPlace, len(resolved))
	for i, s := range resolved {
		places[i] = HomeSectionPlace{ID: s.ID, Shown: !s.Hidden}
	}
	return places, nil
}
