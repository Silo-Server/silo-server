package backup

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/backup/jsonsize"
	"github.com/Silo-Server/silo-server/internal/backup/userdata"
)

// TestParseProfileExportRefusesHostileDocuments: a profile import reads an
// untrusted upload. It carries only the profile's own data, so a document
// holding account or access fields, a newer or foreign format, unknown
// fields or data, or one too large or too deep is refused before anything
// is written.
func TestParseProfileExportRefusesHostileDocuments(t *testing.T) {
	head := `"format":"silo-profile-export","version":1,"server_id":"s1","exported_at":"2026-01-01T00:00:00Z","profile_name":"Main"`
	valid := `{` + head + `,"data":{"ratings":{"ratings":[{"item":"m1","rating":4,"rated_at":"2026-01-01T00:00:00Z"}]}},"items":[]}`
	if _, err := ParseProfileExport([]byte(valid)); err != nil {
		t.Fatalf("a valid document: %v", err)
	}
	cases := []struct {
		name string
		doc  string
		want error
	}{
		{"Live TV allowances", `{` + head + `,"live_tv_targets":[],"data":{},"items":[]}`, ErrProfileImportAccessFields},
		{"a PIN hash", `{` + head + `,"pin_hash":"x","data":{},"items":[]}`, ErrProfileImportAccessFields},
		{"a newer version", fmt.Sprintf(`{"format":"silo-profile-export","version":%d,"data":{}}`, ProfileExportVersion+1), ErrProfileExportTooNew},
		{"unknown fields", `{` + head + `,"extra":true,"data":{},"items":[]}`, nil},
		{"too deep", `{` + head + `,"data":{"ratings":` + strings.Repeat("[", 64) + strings.Repeat("]", 64) + `},"items":[]}`, nil},
		{"too large", `{` + head + `,"profile_name":"` + strings.Repeat("x", MaxProfileImportBytes) + `"}`, ErrProfileImportTooLarge},
		// Each would decode to far more than the document holds.
		{"empty items", `{` + head + `,"data":{},"items":[` + strings.Repeat(`{},`, 99_999) + `{}]}`, jsonsize.ErrTooLarge},
		// A repeat would multiply the import's writes; no export has one.
		{"a repeated rating", `{` + head + `,"data":{"ratings":{"ratings":[{"item":"m1","rating":4,"rated_at":"2026-01-01T00:00:00Z"},{"item":"m1","rating":5,"rated_at":"2026-01-02T00:00:00Z"}]}},"items":[]}`, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParseProfileExport([]byte(c.doc))
			if err == nil {
				t.Fatal("accepted")
			}
			if c.want != nil && !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
			if c.want == nil {
				if _, ok := errors.AsType[*InvalidProfileExportError](err); !ok {
					t.Fatalf("err = %v, want an invalid document", err)
				}
			}
		})
	}
}

// TestImportedCollectionSourcesAreTheEditors: an imported collection's
// sort and sync source are stored as the editors encode them, and one the
// editors would not store is refused when the document is checked: a list
// URL on loopback or link-local, a mode its type does not sync from, or a
// member neither type has.
func TestImportedCollectionSourcesAreTheEditors(t *testing.T) {
	dt, _ := userDataType(userdata.Collections)
	doc := func(collection string) json.RawMessage {
		return json.RawMessage(`{"collections":[{"id":"c1","name":"A","watch_filter":"all","media_filter":"all","items":[],"shared_with":[],` + collection + `}]}`)
	}
	if _, err := dt.Validate(doc(`"type":"mdblist","source_url":"https://mdblist.com/lists/a/b","source_config":{"mode":"mdblist_json","url":"https://mdblist.com/lists/a/b"}`)); err != nil {
		t.Fatalf("an MDBList collection was refused: %v", err)
	}
	for name, collection := range map[string]string{
		"a loopback list":           `"type":"mdblist","source_config":{"mode":"mdblist_json","url":"http://127.0.0.1:8080/lists/a/b"}`,
		"a link-local source url":   `"type":"mdblist","source_url":"http://169.254.169.254/lists/a","source_config":{}`,
		"a TMDB list elsewhere":     `"type":"tmdb","source_config":{"mode":"tmdb_list","url":"http://10.0.0.1/list/1"}`,
		"a manual collection syncs": `"type":"manual","source_config":{"mode":"mdblist_json","url":"https://mdblist.com/lists/a/b"}`,
		"an unknown source member":  `"type":"tmdb","source_config":{"mode":"tmdb_preset","preset":"popular","endpoint":"http://127.0.0.1/"}`,
		"an unknown sort member":    `"type":"manual","sort_config":{"field":"title","order":"asc","blob":"x"}`,
	} {
		if _, err := dt.Validate(doc(collection)); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// Values the collection and page editors store must pass the import checks.
// An export runs those checks too, so one refused value would keep the
// profile from downloading anything.
func TestProfileExportChecksAcceptStoredEditorValues(t *testing.T) {
	collection := func(name, sort, poster string) map[string]json.RawMessage {
		return map[string]json.RawMessage{userdata.Collections: json.RawMessage(fmt.Sprintf(
			`{"collections":[{"id":"c1","type":"manual","watch_filter":"all","media_filter":"all","items":[],"shared_with":[],"name":%q,"sort_config":%s,"poster":%q}]}`,
			name, sort, poster))}
	}
	override := `{"scope":"home","is_user_added":true,"user_section_type":"favorites"}`
	for name, data := range map[string]map[string]json.RawMessage{
		"a blank name":          collection(" ", `{}`, ""),
		"a sort with only pins": collection("A", `{"mode":"manual_pins","pins":["m1"]}`, ""),
		"a long poster URL":     collection("A", `{}`, "https://img.example/"+strings.Repeat("p", 2000)),
		"a full page of overrides": {userdata.Preferences: json.RawMessage(
			`{"section_overrides":[` + strings.Repeat(override+",", 499) + override + `]}`)},
	} {
		t.Run(name, func(t *testing.T) {
			if err := (&ProfileExport{Data: data}).validate(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
