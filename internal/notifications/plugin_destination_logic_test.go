package notifications

import (
	"errors"
	"testing"
)

// A plugin's text can quote a credential it was given. Every value that
// isn't a declared public field is masked, including a stored secret the
// current schema no longer declares; public values stay readable.
// A write the shared merge refuses comes back as the destination API's
// errors: an undeclared field as a field error, a clear of a plain field as
// invalid.
func TestMergePluginSettingsErrors(t *testing.T) {
	channel := PluginChannel{PublicFields: []string{"topic"}, SecretFields: []string{"token"}}
	_, err := mergePluginSettings(channel, pluginSettings{}, map[string]any{"server_url": "http://10.0.0.1"}, nil)
	var settingsErr *PluginDestinationSettingsError
	if !errors.As(err, &settingsErr) || len(settingsErr.Fields) != 1 || settingsErr.Fields[0].Field != "server_url" ||
		settingsErr.Fields[0].Code != "unknown_field" {
		t.Fatalf("undeclared field: %v, want an unknown_field error on server_url", err)
	}
	if _, err := mergePluginSettings(channel, pluginSettings{Values: map[string]any{"topic": "alerts"}}, nil, []string{"topic"}); !errors.Is(err, ErrPluginDestinationInvalid) {
		t.Fatalf("clearing a plain field: %v, want ErrPluginDestinationInvalid", err)
	}
}
