package dialogue

import (
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

func TestLanguageKey(t *testing.T) {
	for tag, want := range map[string]string{
		"en": "en", "eng": "en", "en-US": "en", "en_GB": "en", "pt-BR": "pt", "fr-CA": "fr",
		"zh": "zh", "zh-CN": "zh", "zh-Hans": "zh", "zh-Hant": "zh-Hant", "zh-TW": "zh-Hant", "zh-HK": "zh-Hant", "zh-Hant-TW": "zh-Hant",
		"sr-Latn-RS": "sr-Latn", "und": "und", "x-klingon": "x-klingon", "x-vulcan": "x-vulcan",
	} {
		if got, err := LanguageKey(tag); err != nil || got != want {
			t.Errorf("LanguageKey(%q) = %q, %v; want %q", tag, got, err, want)
		}
	}
	for _, tag := range []string{"", "not a language", "12"} {
		if got, err := LanguageKey(tag); err == nil {
			t.Errorf("LanguageKey(%q) = %q, nil; want an error", tag, got)
		}
	}
}

// TestLanguageKeyKeepsDistinctLanguagesApart pins that dropping the region never
// merges two languages: private-use tags, and a Cantonese tag with a Chinese one.
func TestLanguageKeyKeepsDistinctLanguagesApart(t *testing.T) {
	for _, pair := range [][2]string{{"x-klingon", "x-vulcan"}, {"zh-yue-Hant", "zh-Hant"}, {"zh-yue", "zh"}, {"und", "en"}} {
		a, errA := LanguageKey(pair[0])
		b, errB := LanguageKey(pair[1])
		if errA != nil || errB != nil || a == b {
			t.Errorf("LanguageKey(%q) = %q, %v and LanguageKey(%q) = %q, %v; want two different keys", pair[0], a, errA, pair[1], b, errB)
		}
	}
}

// TestRegionalTagsAreOneLanguage pins the languages the sources of files are
// offered under: regional tags are one language, and private-use tags and the
// scripts of Chinese stay apart.
func TestRegionalTagsAreOneLanguage(t *testing.T) {
	track := func(index int, tag string) models.SubtitleTrack {
		return models.SubtitleTrack{Index: index, ContainerTrackID: "t" + string(rune('1'+index)), Language: tag, Codec: "subrip"}
	}
	file := func(id int, tags ...string) *models.MediaFile {
		f := &models.MediaFile{ID: id}
		for i, tag := range tags {
			f.SubtitleTracks = append(f.SubtitleTracks, track(i, tag))
		}
		return f
	}
	lister := &Lister{Reads: &fakeReads{}}
	for _, tc := range []struct {
		name  string
		files []*models.MediaFile
		want  []string
	}{
		{"files mixing en, en-US and en-GB offer one English", []*models.MediaFile{file(1, "en"), file(2, "en-US", "en-GB")}, []string{"en"}},
		{"two private-use tags stay two languages", []*models.MediaFile{file(1, "x-klingon"), file(2, "x-vulcan")}, []string{"x-klingon", "x-vulcan"}},
		{"the scripts of Chinese stay two languages", []*models.MediaFile{file(1, "zh-Hans", "zh-Hant")}, []string{"zh", "zh-Hant"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			byFile, err := lister.Languages(t.Context(), tc.files)
			if err != nil {
				t.Fatal(err)
			}
			var offered []string
			for _, languages := range byFile {
				offered = append(offered, languages...)
			}
			slices.Sort(offered)
			if got := slices.Compact(offered); !slices.Equal(got, tc.want) {
				t.Errorf("languages offered = %v, want %v", got, tc.want)
			}
		})
	}
}
