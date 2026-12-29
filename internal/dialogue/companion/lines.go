package companion

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/dialogue"
	"github.com/Silo-Server/silo-server/internal/models"
)

const (
	// justSaidWindow is how far before the playhead a line may have ended to
	// count as just said.
	justSaidWindow = 30 * time.Second
	// justSaidLines is how many lines "Just said" shows.
	justSaidLines = 3
)

// Line is one line of dialogue on the playback timeline.
type Line struct {
	Text       string
	Start, End time.Duration
}

// LinesResult is one "Just said" read. Lines is empty unless Status is
// dialogue.FileReady.
type LinesResult struct {
	Status dialogue.FileStatus
	// Language is the transcript language read; "" when the file has no
	// subtitles in the asked language or the profile's.
	Language string
	// Fallback is true when a language other than the one the viewer's own
	// settings name answered: the profile's subtitle language after an asked one
	// with no subtitles, or the file's recap language when neither has any.
	Fallback bool
	Lines    []Line
}

// Transcripts reads one file's transcript; *dialogue.Service is one.
type Transcripts interface {
	Transcript(ctx context.Context, file *models.MediaFile, language string) (dialogue.FileTranscript, error)
}

// FileLanguages lists the languages of a file's text subtitles;
// *dialogue.Lister is one.
type FileLanguages interface {
	Languages(ctx context.Context, files []*models.MediaFile) (map[int][]string, error)
}

// Lines reads "Just said": the last lines of one file's transcript before the
// playhead. It sends nothing to an AI provider.
type Lines struct {
	transcripts Transcripts
	languages   FileLanguages
}

// NewLines returns a Lines that reads transcripts through t and, when neither
// language the viewer names has subtitles, reads the file's recap language from
// the languages l lists.
func NewLines(t Transcripts, l FileLanguages) *Lines { return &Lines{transcripts: t, languages: l} }

// Read answers for the playing file at the playhead at, in the asked language,
// else in profile (the profile's subtitle language), else in the file's recap
// language (recapLanguage). The caller has already checked that the viewer may
// play it. A missing transcript is queued by the read and answers
// dialogue.FilePreparing; a full queue answers dialogue.ErrBusy.
func (l *Lines) Read(ctx context.Context, playing catalog.DialogueFile, asked, profile string, at time.Duration) (LinesResult, error) {
	file := playing.File
	res := LinesResult{Status: dialogue.FileNoSubtitles, Lines: []Line{}}
	var tried []string
	read := func(key string, fallback bool) (bool, error) {
		if key == "" || slices.Contains(tried, key) {
			return false, nil
		}
		tried = append(tried, key)
		got, err := l.transcripts.Transcript(ctx, file, key)
		if err != nil || got.Status == dialogue.FileNoSubtitles {
			return false, err
		}
		res.Status, res.Language, res.Fallback = got.Status, key, fallback
		if got.Status == dialogue.FileReady {
			res.Lines = justSaid(got.Transcript.Cues, at)
		}
		return true, nil
	}
	for i, tag := range []string{asked, profile} {
		key, err := dialogue.LanguageKey(tag)
		if tag == "" || err != nil {
			continue
		}
		done, err := read(key, i == 1 && asked != "")
		if err != nil {
			return LinesResult{}, err
		}
		if done {
			return res, nil
		}
	}
	if l.languages == nil {
		return res, nil
	}
	offered, err := l.languages.Languages(ctx, []*models.MediaFile{file})
	if err != nil {
		return LinesResult{}, fmt.Errorf("list subtitle languages of file %d: %w", file.ID, err)
	}
	if len(offered[file.ID]) == 0 {
		return res, nil
	}
	if _, err := read(recapLanguage(offered[file.ID], playing.OriginalLanguage), true); err != nil {
		return LinesResult{}, err
	}
	return res, nil
}

// justSaid is the last justSaidLines lines that ended in the justSaidWindow
// before at, oldest first. A line that repeats the one before it shows once.
func justSaid(cues []dialogue.Cue, at time.Duration) []Line {
	var window []Line
	for _, c := range cues {
		if c.End > at || c.End < at-justSaidWindow {
			continue
		}
		text := strings.TrimSpace(c.Text)
		if text == "" || (len(window) > 0 && window[len(window)-1].Text == text) {
			continue
		}
		window = append(window, Line{Text: text, Start: c.Start, End: c.End})
	}
	return window[max(len(window)-justSaidLines, 0):]
}
