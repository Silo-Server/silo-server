package companion

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

// TestATranslationTargetIsAnotherSupportedLanguage: a recap is translated into
// the viewer's app language only when a translation can be written into it and
// it is not the recap's own language; a regional variant of the recap's language
// pays nothing.
func TestATranslationTargetIsAnotherSupportedLanguage(t *testing.T) {
	for _, tc := range []struct {
		name, recap, app, want string
	}{
		{"a French viewer on an English recap", "en", "fr", "fr"},
		{"a Brazilian viewer on an English recap", "en", "pt-BR", "pt-BR"},
		{"the pseudo-locale on a French recap", "fr", "en-XA", ""},
		{"a Brazilian viewer on a Portuguese recap", "pt", "pt-BR", ""},
		{"a European viewer on a Portuguese recap", "pt", "pt-PT", ""},
		{"no app language", "en", "", ""},
		{"a tag that is no language", "en", "not a language", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := RecapPlan{language: tc.recap, appLanguage: tc.app}
			if got := plan.translationTarget(); got != tc.want {
				t.Fatalf("target of %q on a %q recap = %q, want %q", tc.app, tc.recap, got, tc.want)
			}
		})
	}
}

func recapToTranslate() []Bullet {
	episode, line, start, text := "episode-1", 7, int64(61_000), "Take in the line!"
	return []Bullet{
		{Text: "Marlow and Ines part ways.", EpisodeID: &episode, Line: &line, StartMS: &start, LineText: &text},
		{Text: "Oren hides it.", EpisodeID: &episode},
	}
}

// TestATranslationReplyReplacesOnlyTheText: a reply is read by the number of the
// bullet it names, in any order, and supplies only the text; the episode, the
// cited line and its time stay the recap's whatever else the reply says.
func TestATranslationReplyReplacesOnlyTheText(t *testing.T) {
	source := recapToTranslate()
	prompt := newTranslationPrompt("en", "fr", source)
	got, err := prompt.parse(`{"bullets":[{"ref":2,"text":"Oren le cache.","line_text":"forged","start_ms":1},{"ref":"1","text":"Marlow et Ines se quittent.","line":99,"episode_id":"other"}]}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := slices.Clone(source)
	want[0].Text, want[1].Text = "Marlow et Ines se quittent.", "Oren le cache."
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("translated bullets = %+v, want only the text replaced", got)
	}
	if source[0].Text != "Marlow and Ines part ways." {
		t.Fatalf("the recap's own bullet changed to %q", source[0].Text)
	}
}

// TestATranslationReplyMustTranslateEveryBulletOnce: a reply that leaves a
// bullet out, names one twice, names one the recap does not have or holds an
// item over the cap is no translation.
func TestATranslationReplyMustTranslateEveryBulletOnce(t *testing.T) {
	prompt := newTranslationPrompt("en", "fr", recapToTranslate())
	for _, tc := range []struct{ name, reply string }{
		{"an item missing", `{"bullets":[{"ref":1,"text":"Un."}]}`},
		{"a bullet named twice", `{"bullets":[{"ref":1,"text":"Un."},{"ref":1,"text":"Deux."}]}`},
		{"a bullet that does not exist", `{"bullets":[{"ref":1,"text":"Un."},{"ref":3,"text":"Trois."}]}`},
		{"an item over the cap", `{"bullets":[{"ref":1,"text":"Un."},{"ref":2,"text":"` + strings.Repeat("x", itemMaxChars+1) + `"}]}`},
		{"no JSON", `Voici la traduction.`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := prompt.parse(tc.reply); err == nil {
				t.Fatalf("parse accepted %q as %+v, want an error", tc.reply, got)
			}
		})
	}
}
