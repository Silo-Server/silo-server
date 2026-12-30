package apiv2

import (
	"encoding/json"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
)

// Kept pages that cannot be read answer without pending, which would say that
// nothing waits.
func TestUnreadableSectionUpdatesHaveNoPending(t *testing.T) {
	got, err := json.Marshal(profileSectionUpdatesOf(handlers.SectionUpdates{Unreadable: true}))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != `{"enabled":false}` {
		t.Errorf("unreadable updates = %s, want only enabled false", got)
	}
}
