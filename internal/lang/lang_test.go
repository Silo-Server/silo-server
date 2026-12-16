package lang

import (
	"slices"
	"testing"
)

func TestCanonicalTag(t *testing.T) {
	cases := map[string]string{
		"": "", "  ": "", "en": "en", "EN": "en", "eng": "en", "ara": "ar", "AR": "ar",
		"Arabic": "", "en_US": "en-US", "pt-BR": "pt-BR", "pt_br": "pt-BR",
		"zh-Hant": "zh-Hant", "ZH-hant-TW": "zh-Hant-TW", "iw": "he", "not a language": "",
		"Klingon": "", "x-private": "x-private",
		"qaa": "qaa", "en-abcde-abcde": "", "en-a-foo-a-bar": "",
		"x-abcde-abcde": "x-abcde-abcde", "en-x-abcde-abcde": "en-x-abcde-abcde",
		"en-a-abcde-abcde": "en-a-abcde-abcde",
		// Grandfathered forms resolve to their registered replacements.
		"i-klingon": "tlh", "en-GB-oed": "en-GB-oxendict", "sgn-BE-FR": "sfb",
		"i-navajo": "nv", "i-notreal": "", "Klingon (TNG)": "",
	}
	for in, want := range cases {
		if got := CanonicalTag(in); got != want {
			t.Errorf("CanonicalTag(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPrimaryLanguage(t *testing.T) {
	for in, want := range map[string]string{"pt-BR": "pt", "zh-Hant": "zh", "eng": "en", "Arabic": "ar", "Bosnian": "bs", "macedonian": "mk", "": "", "unknown": ""} {
		if got := PrimaryLanguage(in); got != want {
			t.Errorf("PrimaryLanguage(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRegisteredTag(t *testing.T) {
	cases := map[string]string{
		"": "", "en": "en", "EN": "en", "eng": "en", "ger": "de", "hi": "hi", "hr": "hr",
		"Arabic": "ar", "english": "en", "pt-BR": "pt-BR", "pt_BR": "pt-BR", "zh-Hant": "zh-Hant",
		"yue": "yue", "fil": "fil", "tl": "fil", "iw": "he",
		// Shaped like a language code but not registered.
		"ai": "", "cc": "", "xx": "", "pb": "", "x-private": "",
		// Not shaped like a language code at all.
		"forced": "", "commentary": "", "zzzz": "",
	}
	for in, want := range cases {
		if got := RegisteredTag(in); got != want {
			t.Errorf("RegisteredTag(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTranslationTag(t *testing.T) {
	valid := map[string]string{
		"en": "en", "EN": "en", "  en  ": "en", "eng": "en",
		"de": "de", "ger": "de", "deu": "de", "fr": "fr",
		"es": "es", "es-419": "es-419", "es-ES": "es-ES",
		"pt-BR": "pt-BR", "pt_br": "pt-BR", "pt-PT": "pt-PT",
		"zh-Hans": "zh-Hans", "zh-Hant": "zh-Hant",
		"zh-CN": "zh-CN", "zh-TW": "zh-TW", "zh-Hans-CN": "zh-Hans-CN", "zh-Hant-TW": "zh-Hant-TW",
		"sr-Latn": "sr-Latn", "sr-Cyrl": "sr-Cyrl", "sr-Latn-RS": "sr-Latn-RS",
		"nb": "nb", "nn": "nn", "no": "no",
		"en-US": "en-US", "en_US": "en-US", "en-GB": "en-GB", "fr-CA": "fr-CA",
		"fil": "fil", "tl": "fil", "iw": "he", "yue": "yue",
		// Suppress-scripts stay, as in CanonicalTag: settings store en-Latn-US
		// that way and localization reads use that key.
		"en-Latn": "en-Latn", "en-Latn-US": "en-Latn-US", "ru-Cyrl": "ru-Cyrl", "pt-Latn-BR": "pt-Latn-BR",
		// UN M.49 numeric regions, including OS world locales.
		"ar-001": "ar-001", "ar_001": "ar-001", "en-001": "en-001", "en-150": "en-150",
	}
	for in, want := range valid {
		got := TranslationTag(in)
		if got != want {
			t.Errorf("TranslationTag(%q) = %q, want %q", in, got, want)
		}
		if canon := CanonicalTag(in); got != canon {
			t.Errorf("TranslationTag(%q) = %q differs from CanonicalTag = %q", in, got, canon)
		}
	}

	rejected := []string{
		"", "   ", "english", "not a language",
		// Private-use tags and subtags.
		"x-foo", "x-custom-1", "x-silo-original",
		"en-x-1", "en-x-2", "en-US-x-private",
		// Extensions.
		"en-u-foo", "en-u-co-phonebk", "ar-EG-u-nu-latn", "en-t-en", "en-a-123",
		// Variants and grandfathered tags.
		"en-1234", "en-aaaaa", "en-1996", "ca-ES-valencia", "en-GB-oxendict", "en-GB-oed", "i-klingon",
		// Extlangs.
		"en-aaa", "en-fra", "zh-cmn", "zh-yue",
		// Unknown, private-use, or non-linguistic primary/script/region subtags, plus alphabetic region groups.
		"zz", "qq", "qaa", "qtz", "und", "und-US", "mul", "zxx", "mis", "root",
		"en-Qaaa", "en-Abcd", "en-Zinh", "en-Zmth", "en-Zsye", "en-Zsym", "en-Zxxx", "en-Zyyy", "en-Zzzz",
		"en-AA", "en-QM", "en-XA", "en-XB", "en-ZZ", "en-QO", "en-000", "en-999",
		"en-EU", "en-UN", "en-EZ",
	}
	for _, in := range rejected {
		if got := TranslationTag(in); got != "" {
			t.Errorf("TranslationTag(%q) = %q, want empty", in, got)
		}
	}
}

func TestISO6392(t *testing.T) {
	for in, want := range map[string]string{"en": "eng", "eng": "eng", "pt-BR": "por", "zh-Hant": "zho", "fr": "fra", "fil": "fil", "": "", "und": "", "x-private": "", "unknown": ""} {
		if got := ISO6392(in); got != want {
			t.Errorf("ISO6392(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCanonical(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"", ""},
		{"   ", ""},
		{"en", "en"},
		{"EN", "en"},
		{" en ", "en"},
		{"eng", "en"},
		{"ENG", "en"},
		{"jpn", "ja"},
		{"ja", "ja"},
		{"fra", "fr"},
		{"fre", "fr"},
		{"fr", "fr"},
		{"deu", "de"},
		{"ger", "de"},
		{"zho", "zh"},
		{"chi", "zh"},
		{"nor", "no"},
		{"nob", "nb"},
		{"nb", "nb"},
		{"nn", "nn"},
		{"fr-CA", "fr"},
		{"en-US", "en"},
		{"pt-BR", "pt"},
		// Languages without a 2-letter form keep their 3-letter code.
		{"fil", "fil"},
		// Unrecognized inputs preserved as lowercase+trimmed.
		{"english", "english"},
		{"klingon", "klingon"},
		{"  Ja  ", "ja"},
	}
	for _, tc := range cases {
		got := Canonical(tc.in)
		if got != tc.want {
			t.Errorf("Canonical(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestCanonicalCountry(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"", ""},
		{"  ", ""},
		{"US", "US"},
		{"us", "US"},
		{" us ", "US"},
		{"GB", "GB"},
		{"JP", "JP"},
		// Three-letter codes get canonicalized to alpha-2.
		{"USA", "US"},
		{"GBR", "GB"},
		{"JPN", "JP"},
		// Unrecognized stays uppercase+trimmed.
		{"United States", "UNITED STATES"},
		{"ZZ", "ZZ"},
	}
	for _, tc := range cases {
		got := CanonicalCountry(tc.in)
		if got != tc.want {
			t.Errorf("CanonicalCountry(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestCanonicalCountries(t *testing.T) {
	cases := []struct {
		in   []string
		want []string
	}{
		{nil, nil},
		{[]string{}, []string{}},
		{[]string{"us", "GBR", "", "  jp  ", "ZZ"}, []string{"US", "GB", "JP", "ZZ"}},
		{[]string{"  ", ""}, []string{}},
		// Spellings that canonicalize to the same code collapse to the first.
		{[]string{"US", "usa", "GB", "us"}, []string{"US", "GB"}},
	}
	for _, tc := range cases {
		got := CanonicalCountries(tc.in)
		if (got == nil) != (tc.want == nil) {
			t.Errorf("CanonicalCountries(%v) nil mismatch: got %v, want %v", tc.in, got, tc.want)
			continue
		}
		if len(got) != len(tc.want) {
			t.Errorf("CanonicalCountries(%v) = %v, want %v", tc.in, got, tc.want)
			continue
		}
		for i := range tc.want {
			if got[i] != tc.want[i] {
				t.Errorf("CanonicalCountries(%v)[%d] = %q, want %q", tc.in, i, got[i], tc.want[i])
			}
		}
	}
}

func TestUniqueCountries(t *testing.T) {
	cases := []struct {
		in   []string
		want []string
	}{
		{nil, nil},
		{[]string{}, []string{}},
		{[]string{"US"}, []string{"US"}},
		{[]string{"US", "US"}, []string{"US"}},
		{[]string{"ES", "AR", "ES", "AR"}, []string{"ES", "AR"}},
		// No canonicalization: hand-entered values are kept as written.
		{[]string{"United States", "US", "United States"}, []string{"United States", "US"}},
	}
	for _, tc := range cases {
		got := UniqueCountries(tc.in)
		if (got == nil) != (tc.want == nil) || !slices.Equal(got, tc.want) {
			t.Errorf("UniqueCountries(%v) = %#v, want %#v", tc.in, got, tc.want)
		}
	}
}

func TestCodeAliases(t *testing.T) {
	for input, want := range map[string][]string{
		"es":    {"es", "spa"},
		"spa":   {"es", "spa"},
		"de":    {"de", "deu", "ger"},
		"zh":    {"zh", "zho", "chi"},
		"eng":   {"en", "eng"},
		"fil":   {"fil"},
		"pt-BR": {"pt-BR"},
		"":      nil,
	} {
		if got := CodeAliases(input); !slices.Equal(got, want) {
			t.Errorf("CodeAliases(%q) = %v, want %v", input, got, want)
		}
	}
}
