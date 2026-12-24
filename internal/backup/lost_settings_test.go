package backup

import (
	"context"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/notifications"
	"github.com/Silo-Server/silo-server/internal/secret"
)

// lostSettingsLoader clears settings this server's key cannot read.
type lostSettingsLoader struct {
	fakeLoader
	lost []string
}

func (l lostSettingsLoader) ClearUnreadableSettings(context.Context, string, *secret.Cipher) ([]string, error) {
	return l.lost, nil
}

// A separate restore asks only for settings an administrator can enter, not
// for those Silo writes itself.
func TestLostSettingsNameOnlyWhatCanBeEntered(t *testing.T) {
	loader := lostSettingsLoader{lost: []string{notifications.SettingWebPushVAPIDKeypair, config.StorageTransitionTargetKey, "tmdb.api_key"}}
	var out strings.Builder
	if _, err := clearLostSettings(t.Context(), loader, "", &Manifest{KeyCheck: "theirs"},
		ValidateOptions{AcceptLostCredentials: true, KeyCheck: "ours"}, nil, false, &out); err != nil {
		t.Fatal(err)
	}
	if want := "Cleared 1 encrypted settings this SECRET_KEY cannot read; enter them again after Silo starts: tmdb.api_key\n"; out.String() != want {
		t.Errorf("output = %q, want %q", out.String(), want)
	}
}
