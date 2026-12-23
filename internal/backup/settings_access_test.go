package backup

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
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
