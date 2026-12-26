package metadata

import (
	"maps"
	"testing"
)

// The tags are the forms the TMDB and TVDB plugins send.
func TestLocalizedTitles(t *testing.T) {
	localized := func(language, title string) TitleAlias {
		return TitleAlias{Title: title, Language: language}
	}
	for _, tc := range []struct {
		name      string
		canonical string
		aliases   []TitleAlias
		want      map[string]string
	}{
		{
			"regions keep their own title and fall back to the language's", "en",
			[]TitleAlias{
				localized("pt-BR", "O Poderoso Chefão"), localized("pt-PT", "O Padrinho"),
				localized("fr-FR", "Le Parrain"), localized("es-MX", "El Padrino MX"), localized("es-ES", "El Padrino"),
			},
			map[string]string{
				"pt": "O Padrinho", "pt-PT": "O Padrinho", "pt-BR": "O Poderoso Chefão",
				"fr": "Le Parrain", "fr-CA": "Le Parrain",
				"es": "El Padrino", "es-ES": "El Padrino", "es-419": "El Padrino MX",
			},
		},
		{
			"Chinese scripts stay apart", "en",
			[]TitleAlias{localized("zh-HK", "教父HK"), localized("zh-TW", "教父TW"), localized("zh-CN", "教父CN")},
			map[string]string{"zh": "教父CN", "zh-Hans": "教父CN", "zh-Hant": "教父TW"},
		},
		{
			"another region's title stands in only where regions don't differ", "en",
			[]TitleAlias{localized("fr-CA", "Breaking Bad : Le chimiste"), localized("ar-SA", "بريكنج باد"), localized("nb-NO", "Kjemi")},
			map[string]string{"fr-CA": "Breaking Bad : Le chimiste", "ar": "بريكنج باد", "no": "Kjemi"},
		},
		{
			"the first provider wins", "en",
			[]TitleAlias{localized("de-DE", "Der Pate"), localized("de", "Pate")},
			map[string]string{"de": "Der Pate"},
		},
		{
			"no title of the item's own to cover a language", "",
			[]TitleAlias{localized("en-US", "The Godfather")},
			map[string]string{"en": "The Godfather", "en-US": "The Godfather", "en-GB": "The Godfather"},
		},
		{
			"only another region's own title goes beside the item's title", "en",
			[]TitleAlias{localized("en-US", "The Sorcerer's Stone"), localized("", "Unknown")},
			map[string]string{"en": "", "en-US": "", "en-GB": ""},
		},
		{
			"an item in a language's other region", "pt-BR",
			[]TitleAlias{localized("pt-BR", "O Poderoso Chefão"), localized("pt-PT", "O Padrinho")},
			map[string]string{"pt": "O Padrinho", "pt-PT": "O Padrinho", "pt-BR": ""},
		},
		{
			"a British title on an English item", "en",
			[]TitleAlias{localized("en-US", "The Sorcerer's Stone"), localized("en-GB", "The Philosopher's Stone")},
			map[string]string{"en": "", "en-US": "", "en-GB": "The Philosopher's Stone"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := map[string]string{}
			for _, title := range localizedTitles(tc.aliases, tc.canonical, nil) {
				got[title.Language] = title.Title
			}
			if !maps.Equal(got, tc.want) {
				t.Errorf("titles = %v, want %v", got, tc.want)
			}
		})
	}
}

// A chosen regional language outside the fixed list gets its own title, or its
// language's.
func TestLocalizedTitlesInAChosenRegion(t *testing.T) {
	saved := &savedLanguages{tags: map[string]struct{}{"ar-SA": {}, "de-AT": {}, "zh-SG": {}, "fr": {}, "pt-BR": {}}}
	got := map[string]string{}
	for _, title := range localizedTitles([]TitleAlias{
		{Title: "العراب", Language: "ar-SA"}, {Title: "Der Pate", Language: "de-DE"}, {Title: "教父", Language: "zh-CN"},
	}, "en", saved.regions()) {
		if saved.has(title.Language) {
			got[title.Language] = title.Title
		}
	}
	if want := map[string]string{"ar-SA": "العراب", "de-AT": "Der Pate"}; !maps.Equal(got, want) {
		t.Errorf("titles = %v, want %v", got, want)
	}
}
