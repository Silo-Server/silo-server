package userdata

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// A stored configuration is unconstrained JSON: a list longer than a row of
// collections holds must not cost one lookup per entry.
func TestRemapCollectionListSkipsOversizedList(t *testing.T) {
	entries := make([]string, MaxCollectionListEntries+1)
	for i := range entries {
		entries[i] = fmt.Sprintf(`{"library_collection_id":"c%d"}`, i)
	}
	config := json.RawMessage(`{"collections":[` + strings.Join(entries, ",") + `]}`)
	_, total, kept, err := RemapCollectionList(config, func(_, id string) (string, bool, error) {
		t.Fatalf("looked up %s", id)
		return "", false, nil
	})
	if err != nil || total != len(entries) || kept != 0 {
		t.Fatalf("total=%d kept=%d err=%v, want %d, 0, nil", total, kept, err, len(entries))
	}
}

// A restored row keeps leaving out the libraries that exist here, and never
// widens a row that showed only libraries this server does not have.
func TestRemapQueryLibrariesLibraryChoice(t *testing.T) {
	toLocal := func(id int) (int, bool) { return id + 10, id < 5 }
	for config, want := range map[string]string{
		`{"library_choice":{"library_ids":[1,7],"mode":"except"}}`: `{"library_choice":{"library_ids":[11],"mode":"except"}}`,
		`{"library_choice":{"library_ids":[1,7],"mode":"only"}}`:   `{"library_choice":{"library_ids":[11],"mode":"only"}}`,
		`{"library_choice":{"library_ids":[7],"mode":"except"}}`:   `{"library_choice":{"mode":"all"}}`,
		`{"library_choice":{"library_ids":[7],"mode":"only"}}`:     ``,
		// The keys a choice replaces refuse nothing, and keep their query format.
		`{"filter_library_id":9,"filter_library_ids":[9],"library_choice":{"library_ids":[1],"mode":"only"}}`: `{"filter_library_id":9,"filter_library_ids":[9],"library_choice":{"library_ids":[11],"mode":"only"}}`,
		`{"library_choice":{"mode":"all"},"library_ids":[9],"media_scope":"movie"}`:                           `{"library_choice":{"mode":"all"},"library_ids":[],"media_scope":"movie"}`,
		`{"filter_library_ids":[9],"library_choice":{"mode":"none"}}`:                                         ``,
	} {
		got, ok := RemapQueryLibraries(json.RawMessage(config), toLocal)
		if ok != (want != "") || string(got) != want {
			t.Errorf("%s = %s, %v; want %q", config, got, ok, want)
		}
	}
}
