package settingsmigrate

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/settingscontract"
)

func planner(t *testing.T) *Planner {
	t.Helper()
	contract, err := settingscontract.Load()
	if err != nil {
		t.Fatalf("loading contract: %v", err)
	}
	return New(contract, settingscontract.ObjectSchemas())
}

func str(v string) *string { return &v }
func boolp(v bool) *bool   { return &v }

// find returns the single row for a key at an identity, failing if there is not
// exactly one.
func find(t *testing.T, res Result, key string, match func(Row) bool) Row {
	t.Helper()
	var hits []Row
	for _, row := range res.Rows {
		if row.Key == key && (match == nil || match(row)) {
			hits = append(hits, row)
		}
	}
	if len(hits) != 1 {
		t.Fatalf("found %d rows for %s, want 1 (rows: %+v, rejects: %+v)",
			len(hits), key, res.Rows, res.Rejects)
	}
	return hits[0]
}

func hasKey(res Result, key string) bool {
	for _, row := range res.Rows {
		if row.Key == key {
			return true
		}
	}
	return false
}

// TestUnconvertibleValuesAreRejectedNotDropped. The whole reason the schema
// ships a rejects table is that an operator should be able to see what did not
// survive rather than learn it from a support ticket.
func TestUnconvertibleValuesAreRejectedNotDropped(t *testing.T) {
	res := planner(t).Plan(Input{
		Profiles: []LegacyProfile{
			{ID: "p1", Language: str("!!!")},
			{ID: "p2", QualityPreference: str("240p")},
		},
		Settings: []LegacySetting{
			{Key: "totally.unknown", Value: "x"},
			{Key: "ui_theme", Value: "not-a-theme"},
		},
		DeviceSettings: []LegacyDeviceSetting{
			{ProfileID: "p1", DeviceID: "d1", Key: "playback.auto_skip_intro", Value: "yes-please"},
			{ProfileID: "p1", DeviceID: "d1", Key: "player.playback_speed", Value: "99"},
		},
	})

	reasons := map[string]string{}
	for _, reject := range res.Rejects {
		reasons[reject.SourceKey] = reject.Reason
	}
	for _, want := range []string{
		"playback.audio_language",    // "!!!" is not a language tag
		"playback.preferred_quality", // 240p was never a quality
		"totally.unknown",
		"ui_theme",                 // not an enum member
		"playback.auto_skip_intro", // not a boolean
		"player.playback_speed",    // out of range
	} {
		if _, ok := reasons[want]; !ok {
			t.Errorf("%s was dropped silently rather than rejected (rejects: %+v)", want, res.Rejects)
		}
	}
	for _, reject := range res.Rejects {
		if strings.TrimSpace(reject.Reason) == "" {
			t.Errorf("reject %+v carries no reason", reject)
		}
	}
}

// TestEveryPlannedRowValidates is the safety net: whatever the rules above
// decide, nothing may reach storage that the mutation endpoint would refuse.
func TestEveryPlannedRowValidates(t *testing.T) {
	contract, err := settingscontract.Load()
	if err != nil {
		t.Fatalf("loading contract: %v", err)
	}
	schemas := settingscontract.ObjectSchemas()

	res := New(contract, schemas).Plan(Input{
		Profiles: []LegacyProfile{{
			ID: "p1", Language: str("ja"), SubtitleMode: str("always"),
			QualityPreference: str("1080p-high"), ShowForcedSubtitles: boolp(false),
		}},
		Settings: []LegacySetting{
			{Key: "ui_theme", Value: "cobalt-studio"},
			{Key: "ui_custom_css", Value: "body { color: red; }"},
			{Key: "subtitle_appearance", Value: `{"fontSize":"large"}`},
		},
		DeviceSettings: []LegacyDeviceSetting{
			{ProfileID: "p1", DeviceID: "d1", Key: "player.audio_sync_ms", Value: "-250"},
		},
		SeriesPrefs:  []LegacySeriesPreference{{ProfileID: "p1", SeriesID: "s1", SubtitleLanguage: str("en")}},
		LibraryPrefs: []LegacyLibraryPreference{{ProfileID: "p1", LibraryID: 2, AudioLanguage: str("de")}},
	})

	if len(res.Rows) == 0 {
		t.Fatal("nothing was planned")
	}
	for _, row := range res.Rows {
		def, ok := contract.Lookup(row.Key)
		if !ok {
			t.Errorf("planned a row for unregistered key %q", row.Key)
			continue
		}
		if err := def.ValueSchema.ValidateValue(row.Value, schemas); err != nil {
			t.Errorf("%s = %s would be refused by the mutation endpoint: %v",
				row.Key, row.Value, err)
		}
		if !def.AllowsScope(row.Scope) {
			t.Errorf("%s planned at %s, which the definition does not allow", row.Key, row.Scope)
		}
		var decoded any
		if err := json.Unmarshal(row.Value, &decoded); err != nil {
			t.Errorf("%s value is not valid JSON: %v", row.Key, err)
		}
	}
}

// TestRenamedAndCanonicalKeysCollapseToOneRow: the legacy device table keys on
// the stored spelling, so one device can hold both player.next_up_prompt_seconds
// and playback.next_up_prompt_seconds. Both become one canonical identity, and
// planning both would trip the unique index — on SQLite that aborts NewUserDB
// and the user's store never opens again. The canonical-keyed value must win:
// the runtime handler writes it first and only best-effort-deletes the alias,
// so it is the newer write.
func TestRenamedAndCanonicalKeysCollapseToOneRow(t *testing.T) {
	for name, ordered := range map[string][]LegacyDeviceSetting{
		"alias first": {
			{ProfileID: "p1", DeviceID: "d1", Key: "player.next_up_prompt_seconds", Value: "45"},
			{ProfileID: "p1", DeviceID: "d1", Key: "playback.next_up_prompt_seconds", Value: "20"},
		},
		"canonical first": {
			{ProfileID: "p1", DeviceID: "d1", Key: "playback.next_up_prompt_seconds", Value: "20"},
			{ProfileID: "p1", DeviceID: "d1", Key: "player.next_up_prompt_seconds", Value: "45"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			res := planner(t).Plan(Input{DeviceSettings: ordered})
			if len(res.Rejects) != 0 {
				t.Fatalf("unexpected rejects: %+v", res.Rejects)
			}
			row := find(t, res, "playback.next_up_prompt_seconds", nil)
			if string(row.Value) != `20` {
				t.Errorf("surviving value = %s, want the canonical-keyed 20", row.Value)
			}
		})
	}

	// A different device is a different identity and must keep its own row.
	res := planner(t).Plan(Input{DeviceSettings: []LegacyDeviceSetting{
		{ProfileID: "p1", DeviceID: "d1", Key: "playback.next_up_prompt_seconds", Value: "20"},
		{ProfileID: "p1", DeviceID: "d2", Key: "player.next_up_prompt_seconds", Value: "45"},
	}})
	if len(res.Rows) != 2 {
		t.Fatalf("distinct devices were merged: %+v", res.Rows)
	}
}

// TestOrphanedProfileRowsAreDropped reproduces a real dev-server migration
// failure: user_device_settings held rows for profiles that had been deleted —
// 46 of them across 14 profiles, predating the cascade the legacy table now
// carries. The canonical table declares the same foreign key, so copying one
// aborted the migration transaction and the server could not start.
func TestOrphanedProfileRowsAreDropped(t *testing.T) {
	res := planner(t).Plan(Input{
		Profiles: []LegacyProfile{{ID: "live"}},
		DeviceSettings: []LegacyDeviceSetting{
			{ProfileID: "live", DeviceID: "d1", Key: "subtitle_appearance",
				Value: `{"fontSize":"large"}`},
			{ProfileID: "deleted", DeviceID: "d1", Key: "subtitle_appearance",
				Value: `{"fontSize":"large"}`},
		},
	})

	for _, row := range res.Rows {
		if row.ProfileID == "deleted" {
			t.Errorf("a row for a deleted profile survived and would trip the FK: %+v", row)
		}
	}
	if !hasKey(res, "playback.subtitle_appearance") {
		t.Error("the live profile's row was dropped along with the orphan")
	}

	// Dropped, not silently discarded: an operator has to be able to see it.
	var recorded bool
	for _, reject := range res.Rejects {
		if strings.Contains(string(reject.Identity), "deleted") {
			recorded = true
		}
	}
	if !recorded {
		t.Errorf("the orphan was dropped without a reject: %+v", res.Rejects)
	}
}
