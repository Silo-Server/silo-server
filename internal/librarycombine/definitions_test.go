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
