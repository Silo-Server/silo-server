package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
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
		todayCodes map[string]int
	}{
		{name: "unset", value: "", state: StateAvailable, episodes: 2, seasons: 2, seasonOne: "requestable", hasRequest: true},
		{name: "on", value: "true", state: StateAvailable, episodes: 2, seasons: 2, seasonOne: "requestable", hasRequest: true},
		{name: "off", value: "false", state: StateDisabled, episodes: 0, seasonOne: "none", todayCodes: map[string]int{"": http.StatusOK, "2027-13-01": http.StatusUnprocessableEntity}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps, _ := catalogDeps(t)
			deps.Requests = fixtureRequests()
			deps.CatalogSettings = fakeCatalogSettings{config.CatalogShowUnavailableEpisodesSettingKey: tc.value}
			h := NewHandler(deps)

			rec := do(t, h, http.MethodGet, Prefix+"/capabilities/unavailable-episodes", "", viewer)
			// The raw object tells an absent unavailable_seasons from an
			// explicit null or false: the contract leaves it out while off.
			var capability map[string]json.RawMessage
			decodeBody(t, rec.Body, &capability)
			if rec.Code != http.StatusOK || string(capability["state"]) != strconv.Quote(tc.state) {
				t.Fatalf("capability = %d %s, want state %q", rec.Code, capability["state"], tc.state)
			}
			seasonsFlag, present := capability["unavailable_seasons"]
			if tc.seasons > 0 {
				if string(seasonsFlag) != "true" {
					t.Fatalf("unavailable_seasons = %s, want true", seasonsFlag)
				}
			} else if present {
				t.Fatalf("unavailable_seasons = %s, want absent", seasonsFlag)
			}

			rec = do(t, h, http.MethodGet, Prefix+"/catalog/items/series:signal-harbor-S01/unavailable-episodes", "", viewer)
			var episodes EpisodeCollection
			decodeBody(t, rec.Body, &episodes)
			if rec.Code != http.StatusOK || len(episodes.Items) != tc.episodes {
				t.Fatalf("unavailable episodes = %d %d items, want %d", rec.Code, len(episodes.Items), tc.episodes)
			}

			rec = do(t, h, http.MethodGet, Prefix+"/catalog/items/series:signal-harbor/unavailable-seasons", "", viewer)
			var seasons UnavailableSeasonCollection
			decodeBody(t, rec.Body, &seasons)
			if rec.Code != http.StatusOK || len(seasons.Items) != tc.seasons {
				t.Fatalf("unavailable seasons = %d %d items, want %d", rec.Code, len(seasons.Items), tc.seasons)
			}
			// Off, the season list answers before checking today, so a blank
			// one gets the empty list; a non-calendar date still fails the
			// framework's format check.
			for today, code := range tc.todayCodes {
				rec = do(t, h, http.MethodGet, Prefix+"/catalog/items/series:signal-harbor/unavailable-seasons?today="+today, "", viewer)
				var answered UnavailableSeasonCollection
				decodeBody(t, rec.Body, &answered)
				if rec.Code != code || len(answered.Items) != 0 {
					t.Fatalf("unavailable seasons with today=%q = %d %d items, want %d and none", today, rec.Code, len(answered.Items), code)
				}
			}

			rec = do(t, h, http.MethodGet, Prefix+"/catalog/items/series:signal-harbor-S01/request-state", "", viewer)
			var state CatalogItemRequestState
			decodeBody(t, rec.Body, &state)
			if rec.Code != http.StatusOK || state.State != tc.seasonOne || (state.Request != nil) != tc.hasRequest || state.SeasonNumber != 1 {
				t.Fatalf("request state = %d %+v, want %q", rec.Code, state, tc.seasonOne)
			}
		})
	}
}
