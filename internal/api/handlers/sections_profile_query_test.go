package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

func customRowConfig(rule string) json.RawMessage {
	return json.RawMessage(`{"media_scope":"movie","match":"all","groups":[{"match":"all","rules":[` + rule + `]}],"sort":{"field":"added_at","order":"desc"}}`)
}

func requireInvalidConfig(t *testing.T, err error, what string) {
	t.Helper()
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok || apiErr.Status != http.StatusBadRequest || apiErr.Code != "invalid_config" {
		t.Fatalf("%s: error = %v, want a 400 invalid_config", what, err)
	}
}

// A profile's layout save refuses a profile-built row whose rules the query
// definition rejects, as the admin section save and the row preview do, but
// keeps a saved row the client resends unchanged, so a row stored before the
// check does not block every later save of the page.
func TestSaveProfileOverridesParsesTheRowsQueryDefinition(t *testing.T) {
	store := newAccountProfileStore(t, "query", "p1")
	h := &SectionHandler{StoreProvider: accountStores{7: store}}
	q := SectionOverridesQuery{UserID: 7, ProfileID: "p1", Scope: "home"}
	save := func(writes ...SectionOverrideWrite) error {
		return h.SaveAccountProfileOverrides(adminContext(), q, access.Scope{}, nil, writes)
	}
	row := func(id, recipe string, config json.RawMessage) SectionOverrideWrite {
		return SectionOverrideWrite{ID: id, UserSectionType: recipe, UserConfig: config}
	}
	valid := customRowConfig(`{"field":"title","op":"contains","value":"star"}`)
	blank := customRowConfig(`{"field":"title","op":"is","value":"  "}`)

	if err := save(row("k1", "custom_filter", valid)); err != nil {
		t.Fatalf("saving a valid custom row: %v", err)
	}
	requireInvalidConfig(t, save(row("k1", "custom_filter", valid), row("k2", "custom_filter", blank)), "new custom row")
	requireInvalidConfig(t, save(row("k2", "genre", blank)), "new legacy genre row")
	// Only the query definition is parsed: a Continue Reading row in its
	// legacy filter_type spelling, which the row still reads, saves as a new
	// row, as a layout import sends it.
	if err := save(row("k1", "custom_filter", valid), row("k4", "continue_watching", json.RawMessage(`{"filter_type":"ebook"}`))); err != nil {
		t.Fatalf("saving a legacy Continue Reading row: %v, want accepted", err)
	}

	// A row saved before the check, resent unchanged, still saves; an edit
	// to it, or a copy under another id, is checked.
	if err := store.SaveSectionOverrides(context.Background(), "p1", "home", "", nil, []userstore.SectionOverride{
		{ID: "k1", ProfileID: "p1", Scope: "home", IsUserAdded: true, UserSectionType: "custom_filter", UserConfig: string(blank)},
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := save(row("k1", "custom_filter", blank)); err != nil {
		t.Fatalf("resending a saved row unchanged: %v, want accepted", err)
	}
	requireInvalidConfig(t, save(row("k1", "custom_filter", customRowConfig(`{"field":"title","op":"is","value":" "}`))), "edited saved row")
	requireInvalidConfig(t, save(row("k1", "custom_filter", blank), row("k3", "custom_filter", blank)), "copy of a saved row")
}
