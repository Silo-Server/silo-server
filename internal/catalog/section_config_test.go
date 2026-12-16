package catalog

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// A row and its See All page read a section config's scope with this one
// parser. Configs that mix a structured media_scope with legacy keys decide
// legacy by whether a legacy key holds a value.
func TestParseSectionConfigScope(t *testing.T) {
	for _, tc := range []struct {
		config    string
		scope     string
		libraries []int
	}{
		{`{"media_scope":"video","library_ids":[4]}`, "video", []int{4}},
		{`{"media_scope":"movie","filter_type":""}`, "movie", nil},
		{`{"media_scope":"movie","filter_library_ids":[]}`, "movie", nil},
		{`{"media_scope":"movie","order":"desc"}`, "", nil},
		{`{"filter_type":"Series","filter_library_id":3}`, "series", []int{3}},
		{`{"filter_type":"movie","match":"all","groups":[],"sort":"title","order":"asc"}`, "movie", nil},
	} {
		got := ParseSectionConfigScope(json.RawMessage(tc.config))
		if got.MediaScope != tc.scope || !slices.Equal(got.LibraryIDs, tc.libraries) {
			t.Errorf("ParseSectionConfigScope(%s) = %+v, want scope %q libraries %v", tc.config, got, tc.scope, tc.libraries)
		}
	}
}

// A rejected config's error reaches an API response, so it names the key that
// failed and never repeats the value that was rejected.
func TestParseSectionQueryDefinitionErrorsDoNotEchoValues(t *testing.T) {
	for _, tc := range []struct {
		name     string
		config   string
		rejected string
		wantKey  string
	}{
		{"unknown sort field", `{"media_scope":"series","sort":{"field":"zzsort"}}`, "zzsort", "sort.field"},
		{"unknown rule field", `{"media_scope":"movie","groups":[{"match":"all","rules":[{"field":"zzfield","op":"is","value":"x"}]}]}`, "zzfield", "rules[0].field"},
		{"unsupported rule op", `{"media_scope":"movie","groups":[{"match":"all","rules":[{"field":"title","op":"zzop","value":"x"}]}]}`, "zzop", "rules[0].op"},
		{"ebook narrator rule", `{"media_scope":"ebook","groups":[{"match":"all","rules":[{"field":"narrator","op":"is","value":"x"}]}]}`, "narrator", "rules[0].field"},
		{"ebook narrator sort", `{"media_scope":"ebook","sort":{"field":"narrator"}}`, "narrator", "sort.field"},
		{"bad duration", `{"media_scope":"movie","groups":[{"match":"all","rules":[{"field":"added_at","op":"in_last","value":"zz9q"}]}]}`, "zz9q", "rules[0]"},
		{"bad duration unit", `{"media_scope":"movie","groups":[{"match":"all","rules":[{"field":"added_at","op":"in_last","value":"30z"}]}]}`, "z", "rules[0]"},
		{"fractional limit", `{"media_scope":"movie","limit":7.25}`, "7.25", "limit"},
		{"fractional library id", `{"filter_library_id":7.25}`, "7.25", "filter_library_id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseSectionQueryDefinition(json.RawMessage(tc.config))
			if err == nil {
				t.Fatal("config accepted")
			}
			if strings.Contains(err.Error(), tc.rejected) {
				t.Errorf("error %q repeats the rejected value %q", err, tc.rejected)
			}
			if !strings.Contains(err.Error(), tc.wantKey) {
				t.Errorf("error %q does not name %q", err, tc.wantKey)
			}
		})
	}
}
