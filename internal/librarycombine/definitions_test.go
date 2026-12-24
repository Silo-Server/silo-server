package librarycombine

import "testing"

// A menu, a pin or a page state that both libraries had is kept once, with the
// choice for the library that stays. The menu schema refuses two entries for
// one place, so a second one would make the whole menu unreadable.
func TestSettingsNameTheLibraryThatStays(t *testing.T) {
	m := mapping{source: 7, target: 3, targetName: "Books", sections: map[string]string{"r7": "r3"}, collections: map[string]string{"c7": "c3"}}
	for _, tt := range []struct{ name, key, value, want string }{
		{"menu", settingPrimaryMenu,
			`{"items":[{"type":"builtin","destination":"home"},{"type":"builtin","destination":"audiobooks"},{"type":"section","library_id":7,"section_id":"r7","label":"New"},{"type":"section","library_id":3,"section_id":"r3","label":"New"},{"type":"collection","collection_id":"c7","label":"Kept"},{"type":"library","library_id":7,"label":"Ebooks"},{"type":"library","library_id":37,"label":"Films"}]}`,
			`{"items":[{"destination":"home","type":"builtin"},{"destination":"audiobooks","type":"builtin"},{"label":"New","library_id":3,"section_id":"r3","type":"section"},{"collection_id":"c3","label":"Kept","type":"collection"},{"label":"Books","library_id":3,"type":"library"},{"label":"Films","library_id":37,"type":"library"}]}`},
		{"pins", settingSidebarPins, `{"7":[{"type":"section","id":"a","label":"A"},{"type":"section","id":"r7","label":"New"}],"3":[{"type":"section","id":"r3","label":"New"}],"home":[]}`,
			`{"3":[{"id":"r3","label":"New","type":"section"},{"id":"a","label":"A","type":"section"}],"home":[]}`},
		{"page state", settingPageState, `{"version":1,"libraries":{"7":{"search":"x"},"3":{"search":"y"}}}`, `{"libraries":{"3":{"search":"y"}},"version":1}`},
		{"hidden", settingHiddenLibraries, `null`, `null`},
	} {
		got, changed := m.setting(tt.key, []byte(tt.value))
		if string(got) != tt.want || changed != (tt.value != tt.want) {
			t.Errorf("%s: %s (changed: %v), want %s", tt.name, got, changed, tt.want)
		}
	}
}

// Someone can store any JSON as the change of a row. It must not end the server
// that combines libraries.
func TestDefinitionsOfAnyShapeAreMapped(t *testing.T) {
	m := mapping{source: 7, target: 3}
	for _, raw := range []string{
		`{"library_ids":[{},{},[],[],7,3,"7",null,null]}`, `{"library_ids":{"7":[7]},"filter_library_ids":7}`,
		`{"filter_library_id":{},"library_id":[7],"library_collection_id":{}}`, `{"collections":[7,{},{},[{}],{"library_collection_id":[]}]}`, `[7]`, `7`, `{`, ``,
	} {
		m.definition(raw)
		for _, key := range librarySettings {
			m.setting(key, []byte(raw))
		}
	}
	for _, items := range []string{`[{"type":{},"library_id":{}},{"type":{},"library_id":{}},[],7]`, `{"7":7}`, `[{"type":"section","section_id":[]},{"type":"section","section_id":[]}]`} {
		m.setting(settingShortcuts, []byte(`{"items":`+items+`}`))
	}
	if got, _, _ := m.definition(`{"library_ids":[{},{},7,3]}`); got != `{"library_ids":[{},{},3]}` {
		t.Errorf("a list with objects became %s", got)
	}
}
