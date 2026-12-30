package config

import (
	"maps"
	"testing"
)

func TestPlanLegacyStorageFoldKeepsSettingsAndLetsAClearStick(t *testing.T) {
	stored := map[string]string{
		"s3.operational_bucket": "old", "s3.operational_endpoint": "https://old.example",
		"s3.operational_access_key": "old-key", "s3.operational_secret_key": "old-secret",
		"s3.public_bucket": "artwork", "s3.public_access_key": "",
		"subtitle_ai.chat_model": "kept",
	}
	folded := maps.Clone(stored)
	maps.Copy(folded, PlanLegacyStorageFold(stored))

	before, after := EffectiveAdminSettings(stored), EffectiveAdminSettings(folded)
	for _, fallback := range legacyAdminSettingFallbacks {
		if before[fallback.canonical] != after[fallback.canonical] {
			t.Errorf("%s changed from %q to %q", fallback.canonical, before[fallback.canonical], after[fallback.canonical])
		}
	}
	for _, key := range []string{"s3.public_access_key", "s3.private_secret_key"} {
		folded[key] = ""
		if got := EffectiveAdminSettings(folded)[key]; got != "" {
			t.Errorf("cleared %s came back as %q", key, got)
		}
	}
	if again := PlanLegacyStorageFold(folded); again != nil {
		t.Errorf("second fold writes %v", again)
	}
}

func TestCheckStorageLinkLifetimes(t *testing.T) {
	for _, tc := range []struct {
		name, key, before, after string
		refused                  bool
	}{
		{"short token", s3TimedLinkTTLSettingKey, "10800", "1", true},
		{"shortest token", s3TimedLinkTTLSettingKey, "10800", "900", false},
		{"stored short token", s3TimedLinkTTLSettingKey, "60", "60", false},
		{"short signed link", s3SignedLinkTTLSettingKey, "4h", "1s", true},
		{"stored short signed link", s3SignedLinkTTLSettingKey, "1s", "1s", false},
	} {
		err := CheckStorageLinkLifetimes(
			EffectiveAdminSettings(map[string]string{tc.key: tc.before}),
			EffectiveAdminSettings(map[string]string{tc.key: tc.after}),
		)
		if (err != nil) != tc.refused {
			t.Errorf("%s: error = %v, want refused %t", tc.name, err, tc.refused)
		}
	}
}
