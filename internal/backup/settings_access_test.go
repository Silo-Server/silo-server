package backup

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// A restored password policy that is weaker than the live one is wider, so a
// restore keeps the live rules.
func TestPasswordPolicyRestoreNeverWeakens(t *testing.T) {
	for _, tt := range []struct {
		key, restored, live string
		wider               bool
	}{
		{config.AuthPasswordMinLengthSettingKey, "8", "12", true},
		{config.AuthPasswordMinLengthSettingKey, "", "12", true},
		// Out of range applies as 8, so it is weaker than a live 12.
		{config.AuthPasswordMinLengthSettingKey, "99", "12", true},
		// A value the setting refuses never replaces a live one, even the default.
		{config.AuthPasswordMinLengthSettingKey, "99", "8", true},
		{config.AuthPasswordRequireSpecialSettingKey, "", "true", true},
		{config.AuthPasswordRequireSpecialSettingKey, "true", "false", false},
	} {
		access, wider := AccessSettingWider(tt.key, tt.restored, tt.live)
		if !access || wider != tt.wider {
			t.Errorf("AccessSettingWider(%s, %q, %q) = %v, %v; want true, %v", tt.key, tt.restored, tt.live, access, wider, tt.wider)
		}
	}
}

// TestLiveTVAccessModeRestoreNeverOpens: a restore moves the Live TV access
// mode from restricted to everyone never, from everyone to restricted
// always. A backup taken before the mode existed has no row, which reads
// as everyone, so it never opens a restricted server either.
func TestLiveTVAccessModeRestoreNeverOpens(t *testing.T) {
	for _, tt := range []struct {
		restored, live string
		wider          bool
	}{
		{"everyone", "restricted", true},
		{"", "restricted", true},
		{"everyone", "garbled", true},
		{"restricted", "everyone", false},
		{"restricted", "", false},
		{"garbled", "", false},
		{"", "", false},
		{"restricted", "restricted", false},
	} {
		access, wider := AccessSettingWider(tv.SettingAccessMode, tt.restored, tt.live)
		if !access || wider != tt.wider {
			t.Errorf("restore %q over live %q: access %v, wider %v, want wider %v", tt.restored, tt.live, access, wider, tt.wider)
		}
	}
}
