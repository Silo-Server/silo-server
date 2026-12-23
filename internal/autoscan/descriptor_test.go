package autoscan

import (
	"testing"
)

// Secret-marked fields are dropped: source_config is plaintext JSONB, so a
// masked input would misrepresent how the value is stored.
func TestConfigFormDropsSecretFields(t *testing.T) {
	got := DescriptorFromMetadata(map[string]any{
		"config_schema": []any{
			map[string]any{"key": "scan_source", "admin_form": map[string]any{
				"fields": []any{
					map[string]any{"key": "root", "label": "Root", "control": "TEXT"},
					map[string]any{"key": "token", "label": "Token", "control": "PASSWORD"},
					map[string]any{"key": "other", "label": "Other", "control": "TEXT", "secret": true},
				},
			}},
		},
	})
	if got.ConfigForm == nil {
		t.Fatal("expected the non-secret field to survive")
	}
	for _, field := range got.ConfigForm.Fields {
		if field.Key != "root" {
			t.Errorf("secret-bearing field %q must not be collected", field.Key)
		}
	}
}
