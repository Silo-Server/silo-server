package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/onboarding"
	"github.com/Silo-Server/silo-server/internal/settingscontract"
)

// cappedPlaybackSettings resolves a profile that stored 4K under a 1080p
// limit: the effective quality is capped, the stored one reported beside it.
type cappedPlaybackSettings struct{ SettingValuesService }

func (cappedPlaybackSettings) ResolveEffectiveSettings(_ context.Context, _ int, q handlers.EffectiveSettingsQuery) ([]handlers.EffectiveSettingValueView, error) {
	var out []handlers.EffectiveSettingValueView
	for _, key := range q.Keys {
		view := handlers.EffectiveSettingValueView{Key: key, Value: json.RawMessage(`"always"`), Source: "profile"}
		if key == "playback.preferred_quality" {
			view.Value = json.RawMessage(`"1080p"`)
			view.StoredValue = json.RawMessage(`"2160p"`)
			view.Constrained = true
			view.ConstrainedBy = &settingscontract.Constraint{PolicyInput: "max_playback_quality", Constraint: settingscontract.ConstraintCeiling}
			view.PermittedValues = []json.RawMessage{json.RawMessage(`"auto"`), json.RawMessage(`"720p"`), json.RawMessage(`"1080p"`)}
		}
		out = append(out, view)
	}
	return out, nil
}

// A limit doesn't change the profile's choice: the sheet shows the stored
// 4K, so keeping it writes nothing, and names the limit as max.
func TestOnboardingCompactFlowShowsAStoredQualityAndItsLimit(t *testing.T) {
	store := newScopedSectionStore(t, "p-owner")
	deps := parityDeps(false)
	deps.Onboarding = handlers.NewOnboardingHandler(scopedSectionStores{store}, onboarding.Gates{}, noInvitationTour{})
	deps.SettingValues = cappedPlaybackSettings{}
	h := newTestHandler(t, deps)
	rec := do(t, h, http.MethodGet, Prefix+"/onboarding/flow?surface=web&format=compact", "", with(bearer(memberToken), "X-Profile-Id", "p-owner"))
	flow := decodeOnboarding[onboarding.Flow](t, rec.Code, rec.Body.Bytes())
	quality, subtitles := flow.Steps[0].Settings[0], flow.Steps[0].Settings[1]
	if quality.Value != "2160p" || quality.Max != "1080p" {
		t.Errorf("quality = %+v, want the stored 2160p with max 1080p", quality)
	}
	if subtitles.Value != "always" || subtitles.Max != "" {
		t.Errorf("subtitles = %+v, want always and no max", subtitles)
	}
	// Without a limit, max is left out.
	plain := newScopedSectionStore(t, "p-plain")
	deps.Onboarding = handlers.NewOnboardingHandler(scopedSectionStores{plain}, onboarding.Gates{}, noInvitationTour{})
	deps.SettingValues = effectivePlaybackSettings{}
	rec = do(t, newTestHandler(t, deps), http.MethodGet, Prefix+"/onboarding/flow?surface=web&format=compact", "", with(bearer(memberToken), "X-Profile-Id", "p-plain"))
	if strings.Contains(rec.Body.String(), `"max"`) {
		t.Errorf("uncapped sheet = %s, want no max", rec.Body.String())
	}
}

// The device headers matter only to the compact sheet. A long name or
// platform is cut to size there, and the tour (no format) answers as it did
// before the headers were read at all.
func TestOnboardingFlowAcceptsLongDeviceHeaders(t *testing.T) {
	h := onboardingTaskHandler(t, onboarding.Gates{})
	headers := with(with(with(bearer(memberToken), "X-Profile-Id", "p-owner"),
		"X-Silo-Device-Platform", strings.Repeat("p", 48)),
		"X-Silo-Device-Name", strings.Repeat("n", 150))
	for _, query := range []string{"?surface=web", "?surface=web&format=compact"} {
		if rec := do(t, h, http.MethodGet, Prefix+"/onboarding/flow"+query, "", headers); rec.Code != http.StatusOK {
			t.Errorf("GET /onboarding/flow%s with long device headers = %d %s, want 200", query, rec.Code, rec.Body.String())
		}
	}
}
