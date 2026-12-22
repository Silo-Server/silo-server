package backup

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/backup/userdata"
)

// Restoring a row needs the libraries it shows, not the ones in keys its
// library choice replaces.
func TestSectionConfigLibrariesFollowsTheChoice(t *testing.T) {
	for config, want := range map[string][]int{
		`{"filter_library_ids":[9]}`: {9},
		`{"filter_library_id":9,"filter_library_ids":[9],"library_ids":[9],"generated_library_id":2,"library_choice":{"mode":"only","library_ids":[1]}}`: {2, 1},
		`{"library_ids":[9],"library_choice":{"mode":"except","library_ids":[1]}}`:                                                                       nil,
	} {
		if got := sectionConfigLibraries(json.RawMessage(config)); !slices.Equal(got, want) {
			t.Errorf("libraries of %s = %v, want %v", config, got, want)
		}
	}
}

// Planning resolves each listed collection with a query, so a backup's
// oversized list must list none.
func TestListedCollectionsIgnoresOversizedList(t *testing.T) {
	entries := make([]string, userdata.MaxCollectionListEntries+1)
	for i := range entries {
		entries[i] = fmt.Sprintf(`{"library_collection_id":"c%d"}`, i)
	}
	over := json.RawMessage(`{"collections":[` + strings.Join(entries, ",") + `]}`)
	if got := listedCollections(over); len(got) != 0 {
		t.Fatalf("oversized list listed %d collections, want 0", len(got))
	}
	full := json.RawMessage(`{"collections":[` + strings.Join(entries[1:], ",") + `]}`)
	if got := listedCollections(full); len(got) != userdata.MaxCollectionListEntries {
		t.Fatalf("full list listed %d collections, want %d", len(got), userdata.MaxCollectionListEntries)
	}
}
