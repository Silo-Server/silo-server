package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/onboarding"
)

// watchHistoryOffer is a fake history import: it offers the step to the
// profiles in offered and records whom it was asked about.
type watchHistoryOffer struct {
	offered map[string]bool
	asked   []string
}

func (w *watchHistoryOffer) OnboardingWatchHistoryOffer(_ context.Context, userID int, profileID string) (string, bool) {
	w.asked = append(w.asked, profileID)
	return "/settings/history-import", userID > 0 && w.offered[profileID]
}

// The compact flow asks history import about the requesting profile and
// lists the watch history step when it is offered, with its route; without
// the dependency the step is never offered.
func TestOnboardingCompactFlowOffersWatchHistory(t *testing.T) {
	owner := with(bearer(memberToken), "X-Profile-Id", "p-owner")
	kid := with(bearer(memberToken), "X-Profile-Id", "p-kid")
	actionsOf := func(t *testing.T, h http.Handler, headers map[string]string) []onboarding.SheetAction {
		t.Helper()
		rec := do(t, h, http.MethodGet, Prefix+"/onboarding/flow?surface=web&format=compact", "", headers)
		doc := decodeOnboarding[compactFlowDoc](t, rec.Code, rec.Body.Bytes())
		var actions []onboarding.SheetAction
		if err := json.Unmarshal(doc.Steps[0]["actions"], &actions); err != nil {
			t.Fatalf("actions = %s: %v", doc.Steps[0]["actions"], err)
		}
		return actions
	}

	offer := &watchHistoryOffer{offered: map[string]bool{"p-owner": true}}
	store := newScopedSectionStore(t, "p-owner", "p-kid")
	deps := parityDeps(false)
	deps.Onboarding = handlers.NewOnboardingHandler(scopedSectionStores{store}, onboarding.Gates{}, noInvitationTour{})
	deps.SettingValues = effectivePlaybackSettings{}
	deps.OnboardingWatchHistory = offer
	h := newTestHandler(t, deps)

	if got := actionsOf(t, h, owner); len(got) != 1 || got[0].ID != onboarding.ActionWatchHistory || got[0].Route != "/settings/history-import" {
		t.Errorf("offered profile: actions = %+v, want watch_history with its route", got)
	}
	if got := actionsOf(t, h, kid); len(got) != 0 {
		t.Errorf("refused profile: actions = %+v, want none", got)
	}
	if len(offer.asked) != 2 || offer.asked[0] != "p-owner" || offer.asked[1] != "p-kid" {
		t.Errorf("history import was asked about %v, want the requesting profiles", offer.asked)
	}

	t.Run("without history import", func(t *testing.T) {
		if got := actionsOf(t, onboardingTaskHandler(t, onboarding.Gates{}), owner); len(got) != 0 {
			t.Errorf("actions = %+v, want none", got)
		}
	})
}
