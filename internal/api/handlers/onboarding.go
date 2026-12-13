package handlers

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/onboarding"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type InvitationTourReader interface {
	SkippedTour(ctx context.Context, userID int, tourID string) (bool, error)
}

// OnboardingHandler serves the tour manifest and per-profile progress.
type OnboardingHandler struct {
	storeProvider userstore.UserStoreProvider
	gates         onboarding.Gates
	invitations   InvitationTourReader
}

// NewOnboardingHandler creates a new OnboardingHandler.
func NewOnboardingHandler(provider userstore.UserStoreProvider, gates onboarding.Gates, invitations InvitationTourReader) *OnboardingHandler {
	return &OnboardingHandler{storeProvider: provider, gates: gates, invitations: invitations}
}
