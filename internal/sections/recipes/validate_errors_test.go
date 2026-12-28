package recipes

import (
	"encoding/json"
	"strings"
	"testing"
)

// A recipe's Validate error reaches the client as the 400 message on save and
// preview, and api-contract.md says rejected values are never echoed. Each
// case carries a sentinel the message must not contain and the field or
// location it must still name.
func TestRecipeValidateErrorsDoNotEchoValues(t *testing.T) {
	longName := "zzname" + strings.Repeat("x", 80)
	for _, tc := range []struct {
		name     string
		recipe   string
		config   string
		rejected string
		wantKey  string
	}{
		{"format_showcase format", "format_showcase", `{"format":"zzformat"}`, "zzformat", "format_showcase: format"},
		{"format_showcase sort", "format_showcase", `{"format":"4k","sort":"zzsort"}`, "zzsort", "format_showcase: sort"},
		{"genre_roulette rotation_cadence", "genre_roulette", `{"rotation_cadence":"zzcadence"}`, "zzcadence", "rotation_cadence"},
		{"editorial_spotlight rotation_cadence", "editorial_spotlight", `{"subject_type":"director","subject":"x","rotation_cadence":"zzcadence"}`, "zzcadence", "rotation_cadence"},
		{"editorial_spotlight subject_type", "editorial_spotlight", `{"subject_type":"zzsubject"}`, "zzsubject", "subject_type"},
		{"mood_collection mood", "mood_collection", `{"mood":"zzmood"}`, "zzmood", "mood"},
		{"seasonal mode", "seasonal_themed", `{"mode":"zzmode"}`, "zzmode", "mode"},
		{"seasonal source", "seasonal_themed", `{"source":"zzsource"}`, "zzsource", "source"},
		{"seasonal vibes theme", "seasonal_themed", `{"vibes":{"zztheme":"x"}}`, "zztheme", "vibes"},
		{"seasonal vibes vibe", "seasonal_themed", `{"vibes":{"valentines":"zzvibe"}}`, "zzvibe", "vibes"},
		{"seasonal theme_dates theme", "seasonal_themed", `{"theme_dates":{"zztheme":{"start":"01-01","end":"01-02"}}}`, "zztheme", "theme_dates"},
		{"seasonal theme_dates start", "seasonal_themed", `{"theme_dates":{"valentines":{"start":"zz-zz","end":"02-14"}}}`, "zz-zz", "start"},
		{"seasonal theme_dates end", "seasonal_themed", `{"theme_dates":{"valentines":{"start":"02-07","end":"zz-zz"}}}`, "zz-zz", "end"},
		{"seasonal enabled_themes", "seasonal_themed", `{"enabled_themes":["zztheme"]}`, "zztheme", "enabled_themes"},
		{"seasonal legacy theme", "seasonal_themed", `{"theme":"zztheme"}`, "zztheme", "theme"},
		{"seasonal holiday name length", "seasonal_themed", `{"custom_holidays":[{"name":"` + longName + `","start":"01-01","end":"01-02","list_url":"https://mdblist.com/lists/a/b"}]}`, "zzname", "custom holiday 1"},
		{"seasonal holiday start", "seasonal_themed", `{"custom_holidays":[{"name":"zzholiday","start":"zz-zz","end":"01-02","list_url":"https://mdblist.com/lists/a/b"}]}`, "zz-zz", "custom holiday 1"},
		{"seasonal holiday end", "seasonal_themed", `{"custom_holidays":[{"name":"zzholiday","start":"01-01","end":"zz-zz","list_url":"https://mdblist.com/lists/a/b"}]}`, "zz-zz", "custom holiday 1"},
		{"seasonal holiday list_url", "seasonal_themed", `{"custom_holidays":[{"name":"zzholiday","start":"01-01","end":"01-02","list_url":"https://zzhost.example/x"}]}`, "zzhost", "custom holiday 1"},
		{"custom_filter filter shape", "custom_filter", `{"filter":[1]}`, "interface", "filter"},
		// A map's keys are admin-typed, so a wrong-typed value under one names
		// only the config key that holds the map.
		{"seasonal vibes wrong type", "seasonal_themed", `{"vibes":{"zztheme":7}}`, "zztheme", "vibes"},
		{"seasonal theme_dates wrong type", "seasonal_themed", `{"theme_dates":{"zztheme":{"start":7}}}`, "zztheme", "theme_dates"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertValidateRejectsWithoutEcho(t, tc.recipe, tc.config, tc.rejected, tc.wantKey)
		})
	}

	// A holiday's name is admin-typed text, so its messages locate the holiday
	// by position instead.
	t.Run("seasonal holiday name", func(t *testing.T) {
		assertValidateRejectsWithoutEcho(t, "seasonal_themed",
			`{"custom_holidays":[{"name":"zzholiday","start":"zz-zz","end":"01-02","list_url":"https://mdblist.com/lists/a/b"}]}`,
			"zzholiday", "custom holiday 1")
	})
}

func assertValidateRejectsWithoutEcho(t *testing.T, recipe, config, rejected, wantKey string) {
	t.Helper()
	rec, ok := Get(recipe)
	if !ok {
		t.Fatalf("recipe %q is not registered", recipe)
	}
	err := rec.Validate(json.RawMessage(config))
	if err == nil {
		t.Fatal("config accepted")
	}
	if strings.Contains(err.Error(), rejected) {
		t.Errorf("error %q repeats %q", err, rejected)
	}
	if !strings.Contains(err.Error(), wantKey) {
		t.Errorf("error %q does not name %q", err, wantKey)
	}
}
