package apiv2

import (
	"context"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
)

// fakeCatalogSettings answers catalog setting reads from a map; a missing
// key reads as unset.
type fakeCatalogSettings map[string]string

func (f fakeCatalogSettings) Get(_ context.Context, key string) (string, error) {
	return f[key], nil
}

// The administrator's switch turns the whole feature off: the capability
// reports it disabled, the lists answer nothing, and a season offers no
// request. Unset or on keeps it available.
func TestUnavailableEpisodesFollowTheAdministratorSwitch(t *testing.T) {
	viewer := with(bearer(memberToken), "X-Profile-Id", "p-owner")
	for _, tc := range []struct {
		name       string
		value      string
		state      string
		episodes   int
		seasons    int
		seasonOne  string
		hasRequest bool
	}{
		{name: "unset", value: "", state: StateAvailable, episodes: 2, seasons: 2, seasonOne: "requestable", hasRequest: true},
		{name: "on", value: "true", state: StateAvailable, episodes: 2, seasons: 2, seasonOne: "requestable", hasRequest: true},
		{name: "off", value: "false", state: StateDisabled, episodes: 0, seasonOne: "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps, _ := catalogDeps(t)
			deps.Requests = fixtureRequests()
			deps.CatalogSettings = fakeCatalogSettings{config.CatalogShowUnavailableEpisodesSettingKey: tc.value}
			h := NewHandler(deps)

			rec := do(t, h, http.MethodGet, Prefix+"/capabilities/unavailable-episodes", "", viewer)
			// A pointer tells an absent unavailable_seasons from an explicit
			// false: the contract leaves it out while the feature is off.
			var capability struct {
				Capability
				UnavailableSeasons *bool `json:"unavailable_seasons"`
			}
			decodeBody(t, rec.Body, &capability)
			if rec.Code != http.StatusOK || capability.State != tc.state {
				t.Fatalf("capability = %d %+v, want state %q", rec.Code, capability, tc.state)
			}
			if tc.seasons > 0 {
				if capability.UnavailableSeasons == nil || !*capability.UnavailableSeasons {
					t.Fatalf("unavailable_seasons = %v, want true", capability.UnavailableSeasons)
				}
			} else if capability.UnavailableSeasons != nil {
				t.Fatalf("unavailable_seasons = %v, want absent", *capability.UnavailableSeasons)
			}

			rec = do(t, h, http.MethodGet, Prefix+"/catalog/items/series:severance-S01/unavailable-episodes", "", viewer)
			var episodes EpisodeCollection
			decodeBody(t, rec.Body, &episodes)
			if rec.Code != http.StatusOK || len(episodes.Items) != tc.episodes {
				t.Fatalf("unavailable episodes = %d %d items, want %d", rec.Code, len(episodes.Items), tc.episodes)
			}

			rec = do(t, h, http.MethodGet, Prefix+"/catalog/items/series:severance/unavailable-seasons", "", viewer)
			var seasons UnavailableSeasonCollection
			decodeBody(t, rec.Body, &seasons)
			if rec.Code != http.StatusOK || len(seasons.Items) != tc.seasons {
				t.Fatalf("unavailable seasons = %d %d items, want %d", rec.Code, len(seasons.Items), tc.seasons)
			}

			rec = do(t, h, http.MethodGet, Prefix+"/catalog/items/series:severance-S01/request-state", "", viewer)
			var state CatalogItemRequestState
			decodeBody(t, rec.Body, &state)
			if rec.Code != http.StatusOK || state.State != tc.seasonOne || (state.Request != nil) != tc.hasRequest || state.SeasonNumber != 1 {
				t.Fatalf("request state = %d %+v, want %q", rec.Code, state, tc.seasonOne)
			}
		})
	}
}
