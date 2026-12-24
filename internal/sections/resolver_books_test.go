package sections

import (
	"encoding/json"
	"testing"
)

// The Continue Reading row that every Home got does not come beside one that the
// profile made for itself before, on Home or in its settings.
func TestOwnReadingRowReplacesTheDefaultOne(t *testing.T) {
	own := ProfileSectionOverride{ID: "own", UserSectionType: SectionContinueWatching, UserConfig: json.RawMessage(`{"filter_type":"ebook"}`)}
	hidden, removed, listening := own, own, own
	hidden.Hidden, removed.Removed = true, true
	listening.UserConfig = json.RawMessage(`{"continue_type":"listening"}`)
	everyones := &PageSection{ID: "default", SectionType: SectionContinueWatching, Config: json.RawMessage(`{"continue_type": "reading"}`)}
	narrowed := &PageSection{ID: "narrowed", SectionType: SectionContinueWatching, Config: json.RawMessage(`{"continue_type":"reading","library_ids":[1]}`)}
	for name, tc := range map[string]struct {
		admin     *PageSection
		overrides []ProfileSectionOverride
		want      bool
	}{
		"none of its own":            {everyones, nil, true},
		"its own":                    {everyones, []ProfileSectionOverride{own}, false},
		"its own, hidden":            {everyones, []ProfileSectionOverride{hidden}, false},
		"its own, removed since":     {everyones, []ProfileSectionOverride{removed}, true},
		"its own for listening":      {everyones, []ProfileSectionOverride{listening}, true},
		"a changed default":          {everyones, []ProfileSectionOverride{own, {ID: "o", SectionID: "default", Title: "My books"}}, true},
		"one the admin made of some": {narrowed, []ProfileSectionOverride{own}, true},
	} {
		for page, rows := range map[string][]ResolvedSection{
			"Home":     Resolve([]*PageSection{tc.admin}, tc.overrides),
			"settings": ResolveForSettings([]*PageSection{tc.admin}, tc.overrides),
		} {
			got := false
			for _, row := range rows {
				got = got || row.ID == tc.admin.ID
			}
			if got != tc.want {
				t.Errorf("%s: %s has the row of everyone = %v, want %v", name, page, got, tc.want)
			}
		}
	}
}
