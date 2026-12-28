package companion

import (
	"context"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/dialogue"
	"github.com/Silo-Server/silo-server/internal/models"
)

// fakeTranscripts answers each language from a map; a language not in it has
// no subtitles on the file. asked lists the languages it was asked for.
type fakeTranscripts struct {
	byLanguage map[string]dialogue.FileStatus
	asked      []string
}

// fakeLanguages offers the same languages for every file.
type fakeLanguages []string

func (f fakeLanguages) Languages(_ context.Context, files []*models.MediaFile) (map[int][]string, error) {
	out := map[int][]string{}
	for _, file := range files {
		if len(f) > 0 {
			out[file.ID] = f
		}
	}
	return out, nil
}

func (f *fakeTranscripts) Transcript(_ context.Context, _ *models.MediaFile, language string) (dialogue.FileTranscript, error) {
	f.asked = append(f.asked, language)
	status, ok := f.byLanguage[language]
	if !ok {
		status = dialogue.FileNoSubtitles
	}
	return dialogue.FileTranscript{Status: status}, nil
}

// TestReadChoosesTheLanguage pins which language "Just said" reads and when
// it reports the profile's language as a fallback: only when a language was
// asked for and the file has no subtitles in it.
func TestReadChoosesTheLanguage(t *testing.T) {
	for _, tc := range []struct {
		name         string
		asked        string
		profile      string
		original     string
		offered      []string
		byLanguage   map[string]dialogue.FileStatus
		wantStatus   dialogue.FileStatus
		wantLanguage string
		wantFallback bool
		wantAsked    []string
	}{
		{
			name: "the asked language when the file has it", asked: "es", profile: "en",
			byLanguage: map[string]dialogue.FileStatus{"es": dialogue.FileReady, "en": dialogue.FileReady},
			wantStatus: dialogue.FileReady, wantLanguage: "es", wantAsked: []string{"es"},
		},
		{
			name: "a region tag reads the language transcript", asked: "en-GB",
			byLanguage: map[string]dialogue.FileStatus{"en": dialogue.FileReady},
			wantStatus: dialogue.FileReady, wantLanguage: "en", wantAsked: []string{"en"},
		},
		{
			name: "the profile language when the asked one has no subtitles", asked: "fr", profile: "en",
			byLanguage: map[string]dialogue.FileStatus{"en": dialogue.FileReady},
			wantStatus: dialogue.FileReady, wantLanguage: "en", wantFallback: true, wantAsked: []string{"fr", "en"},
		},
		{
			name: "the profile language when nothing was asked is no fallback", profile: "en",
			byLanguage: map[string]dialogue.FileStatus{"en": dialogue.FilePreparing},
			wantStatus: dialogue.FilePreparing, wantLanguage: "en", wantAsked: []string{"en"},
		},
		{
			name: "a transcript still being built is not replaced by the profile language", asked: "fr", profile: "en",
			byLanguage: map[string]dialogue.FileStatus{"fr": dialogue.FilePreparing, "en": dialogue.FileReady},
			wantStatus: dialogue.FilePreparing, wantLanguage: "fr", wantAsked: []string{"fr"},
		},
		{
			name: "neither language has subtitles", asked: "fr", profile: "de",
			byLanguage: map[string]dialogue.FileStatus{"en": dialogue.FileReady},
			wantStatus: dialogue.FileNoSubtitles, wantAsked: []string{"fr", "de"},
		},
		{
			name: "the same language is asked once", asked: "en", profile: "en-US",
			wantStatus: dialogue.FileNoSubtitles, wantAsked: []string{"en"},
		},
		{name: "no language to ask", wantStatus: dialogue.FileNoSubtitles},
		{
			name: "no language asked or set reads English and says it fell back", offered: []string{"de", "en"},
			byLanguage: map[string]dialogue.FileStatus{"en": dialogue.FileReady, "de": dialogue.FileReady},
			wantStatus: dialogue.FileReady, wantLanguage: "en", wantFallback: true, wantAsked: []string{"en"},
		},
		{
			name: "without English text, the title's original language", original: "ja", offered: []string{"ar", "es", "ja"},
			byLanguage: map[string]dialogue.FileStatus{"ja": dialogue.FileReady},
			wantStatus: dialogue.FileReady, wantLanguage: "ja", wantFallback: true, wantAsked: []string{"ja"},
		},
		{
			name: "without English text, the original language in another script", original: "zh", offered: []string{"ar", "es", "zh-Hant"},
			byLanguage: map[string]dialogue.FileStatus{"zh-Hant": dialogue.FileReady},
			wantStatus: dialogue.FileReady, wantLanguage: "zh-Hant", wantFallback: true, wantAsked: []string{"zh-Hant"},
		},
		{
			name: "without English text, a Cantonese film's written Chinese", original: "yue", offered: []string{"es", "zh"},
			byLanguage: map[string]dialogue.FileStatus{"zh": dialogue.FileReady},
			wantStatus: dialogue.FileReady, wantLanguage: "zh", wantFallback: true, wantAsked: []string{"zh"},
		},
		{
			name: "without English text, one that translates well when the original has no text", original: "en", offered: []string{"ar", "bg", "de", "es-419"},
			byLanguage: map[string]dialogue.FileStatus{"es": dialogue.FileReady},
			wantStatus: dialogue.FileReady, wantLanguage: "es", wantFallback: true, wantAsked: []string{"es"},
		},
		{
			name: "without English text, the first language when none of those is there", offered: []string{"th", "ko"},
			byLanguage: map[string]dialogue.FileStatus{"ko": dialogue.FileReady},
			wantStatus: dialogue.FileReady, wantLanguage: "ko", wantFallback: true, wantAsked: []string{"ko"},
		},
		{
			name: "the file's language answers after the asked and profile languages have none", asked: "fr", profile: "es", offered: []string{"en"},
			byLanguage: map[string]dialogue.FileStatus{"en": dialogue.FileReady},
			wantStatus: dialogue.FileReady, wantLanguage: "en", wantFallback: true, wantAsked: []string{"fr", "es", "en"},
		},
		{
			name: "a language already tried is not asked again", asked: "en", offered: []string{"en"},
			wantStatus: dialogue.FileNoSubtitles, wantAsked: []string{"en"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeTranscripts{byLanguage: tc.byLanguage}
			got, err := NewLines(f, fakeLanguages(tc.offered)).Read(t.Context(), catalog.DialogueFile{File: &models.MediaFile{ID: 1}, OriginalLanguage: tc.original}, tc.asked, tc.profile, 0)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != tc.wantStatus || got.Language != tc.wantLanguage || got.Fallback != tc.wantFallback {
				t.Fatalf("read = (%s, %q, fallback %v), want (%s, %q, fallback %v)",
					got.Status, got.Language, got.Fallback, tc.wantStatus, tc.wantLanguage, tc.wantFallback)
			}
			if !slices.Equal(f.asked, tc.wantAsked) {
				t.Fatalf("languages asked = %v, want %v", f.asked, tc.wantAsked)
			}
		})
	}
}
