package apiv2

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/onboarding"
)

// skipMarkers answers whether the server has intro and recap markers.
type skipMarkers struct {
	intro, recap bool
	err          error
}

func (m skipMarkers) SkipMarkersPresent(context.Context) (bool, bool, error) {
	return m.intro, m.recap, m.err
}

// recordingPlaybackSettings resolves the effective playback settings and
// records every key the sheet asked for.
type recordingPlaybackSettings struct {
	effectivePlaybackSettings
	mu    *sync.Mutex
	asked *[]string
}

func (r recordingPlaybackSettings) ResolveEffectiveSettings(ctx context.Context, userID int, q handlers.EffectiveSettingsQuery) ([]handlers.EffectiveSettingValueView, error) {
	r.mu.Lock()
	*r.asked = append(*r.asked, q.Keys...)
	r.mu.Unlock()
	return r.effectivePlaybackSettings.ResolveEffectiveSettings(ctx, userID, q)
}

// The introduction never asks about quality: the sheet doesn't read it, show
// it or mention it, on any surface.
func TestOnboardingCompactFlowNeverReadsQuality(t *testing.T) {
	var mu sync.Mutex
	var asked []string
	deps := parityDeps(false)
	deps.Onboarding = handlers.NewOnboardingHandler(scopedSectionStores{newScopedSectionStore(t, "p-owner")}, onboarding.Gates{}, noInvitationTour{})
	deps.SettingValues = recordingPlaybackSettings{mu: &mu, asked: &asked}
	deps.OnboardingSkipMarkers = skipMarkers{intro: true, recap: true}
	h := newTestHandler(t, deps)
	for _, surface := range []string{"web", "phone", "tv"} {
		rec := do(t, h, http.MethodGet, Prefix+"/onboarding/flow?surface="+surface+"&format=compact", "",
			with(with(bearer(memberToken), "X-Profile-Id", "p-owner"), "X-Silo-Device-Id", "phone-1"))
		if rec.Code != http.StatusOK || strings.Contains(strings.ToLower(rec.Body.String()), "quality") {
			t.Errorf("%s compact flow = %d %s, want 200 with no quality", surface, rec.Code, rec.Body.String())
		}
	}
	if slices.Contains(asked, "playback.preferred_quality") || len(asked) == 0 {
		t.Errorf("the sheet read %v, want the How you watch keys and never quality", asked)
	}
}

// The skip choices follow the server's markers, read through the real
// handler. A failed marker check leaves them out without failing the sheet.
func TestOnboardingCompactFlowOffersSkipsWithMarkers(t *testing.T) {
	for _, tc := range []struct {
		name    string
		markers OnboardingSkipMarkers
		want    []string
	}{
		{"no marker service", nil, nil},
		{"no markers", skipMarkers{}, nil},
		{"intros only", skipMarkers{intro: true}, []string{"playback.intro_skip_mode"}},
		{"both", skipMarkers{intro: true, recap: true}, []string{"playback.intro_skip_mode", "playback.auto_skip_recap"}},
		{"check failed", skipMarkers{intro: true, recap: true, err: errors.New("database down")}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps := parityDeps(false)
			deps.Onboarding = handlers.NewOnboardingHandler(scopedSectionStores{newScopedSectionStore(t, "p-owner")}, onboarding.Gates{}, noInvitationTour{})
			deps.SettingValues = effectivePlaybackSettings{}
			deps.OnboardingSkipMarkers = tc.markers
			rec := do(t, newTestHandler(t, deps), http.MethodGet, Prefix+"/onboarding/flow?surface=web&format=compact", "", with(bearer(memberToken), "X-Profile-Id", "p-owner"))
			flow := decodeOnboarding[onboarding.Flow](t, rec.Code, rec.Body.Bytes())
			settings := flow.Steps[0].Settings
			var skips []string
			for _, spec := range settings[3:] {
				skips = append(skips, spec.Key)
			}
			if !slices.Equal(skips, tc.want) {
				t.Errorf("skip settings = %v, want %v", skips, tc.want)
			}
			for _, spec := range settings[3:] {
				want := map[string]string{"playback.intro_skip_mode": "always", "playback.auto_skip_recap": "false"}[spec.Key]
				if spec.Value != want {
					t.Errorf("%s = %q, want %q", spec.Key, spec.Value, want)
				}
			}
		})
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
