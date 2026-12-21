package handlers

import (
	"context"
	"log/slog"
)

// HistoryImportOnboardingRoute is the web page the introduction's "Bring
// your watch history" step leads to.
const HistoryImportOnboardingRoute = "/settings/history-import"

// SetImportProviders installs how the onboarding offer learns which watch
// providers are installed and can import history. Without it the offer
// counts no watch provider.
func (h *HistoryImportHandler) SetImportProviders(list func() []string) {
	if h != nil {
		h.importProviders = list
	}
}

// OnboardingWatchHistoryOffer is the seam the compact introduction reads to
// decide whether it offers "Bring your watch history" to a profile
// (historyimport.Service.WatchHistoryOfferFor): never to a child profile,
// nor with personal imports off, nor when nothing is left to import from. A
// failed read leaves the step out rather than offer it on a guess.
func (h *HistoryImportHandler) OnboardingWatchHistoryOffer(ctx context.Context, userID int, profileID string) (route string, offered bool) {
	if h == nil || h.service == nil {
		return "", false
	}
	var providers []string
	if h.importProviders != nil {
		providers = h.importProviders()
	}
	offer, err := h.service.WatchHistoryOfferFor(ctx, userID, profileID, providers)
	if err != nil {
		slog.WarnContext(ctx, "history import: reading the onboarding offer failed; leaving the step out",
			"component", "api", "user_id", userID, "error", err)
		return "", false
	}
	if !offer.Offered {
		return "", false
	}
	return HistoryImportOnboardingRoute, true
}
