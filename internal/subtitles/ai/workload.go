package ai

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// repeatWindow is how close to its last appearance a repeated text must
	// start to reuse that translation. Typeset signs and karaoke repeat a text
	// many times within seconds. A short line of dialogue that comes back in a
	// later scene can need another wording, so it is translated again.
	repeatWindow = 30 * time.Second

	// maxTranslateTexts and maxTranslateChars bound what one translation sends
	// to the provider, counted once repeats are merged. A feature film has
	// about 2,000 lines and 80,000 characters.
	maxTranslateTexts = 10_000
	maxTranslateChars = 500_000

	// maxCuesPerUpdate bounds the cues in one progress callback, which becomes
	// one realtime message. A single translated text can fill thousands.
	maxCuesPerUpdate = 200
)

// errTooMuchText reports a track over the per-translation limits.
var errTooMuchText = errors.New("too much text to translate")

var (
	markupTag = regexp.MustCompile(`<[^>]*>|\{[^}]*\}`)

	// vectorDrawing matches a whole ASS drawing: a move to a point, then at
	// least one line or curve with coordinates, and only commands and numbers
	// from start to end.
	vectorDrawing = func() *regexp.Regexp {
		const (
			number = `[+-]?(?:\d+\.?\d*|\.\d+)(?:[eE][+-]?\d+)?`
			points = `\s*` + number + `(?:\s+` + number + `)+`
			step   = `(?:\s*[mnlbspc](?:` + points + `)?)*`
		)
		return regexp.MustCompile(`^\s*[mn]` + points + step + `\s*[lbs]` + points + step + `\s*$`)
	}()
)

// isDrawing reports whether a cue is an ASS vector drawing. Converting ASS to
// SRT or WebVTT loses the {\p1} marker and leaves the commands as text.
func isDrawing(cue SubtitleCue) bool {
	return vectorDrawing.MatchString(markupTag.ReplaceAllString(cueText(cue), ""))
}

// withoutDrawings returns the cues that are not vector drawings.
func withoutDrawings(cues []SubtitleCue) []SubtitleCue {
	kept := make([]SubtitleCue, 0, len(cues))
	for _, cue := range cues {
		if !isDrawing(cue) {
			kept = append(kept, cue)
		}
	}
	return kept
}

func cueText(cue SubtitleCue) string {
	return strings.Join(cue.Lines, "\n")
}

// textGroup is one text to translate and the indexes of the cues that show it.
type textGroup struct {
	text string
	cues []int
}

// groupRepeats merges cues that repeat a text within repeatWindow of its
// previous appearance. Groups keep the order of their first cue.
func groupRepeats(cues []SubtitleCue) []textGroup {
	groups := make([]textGroup, 0, len(cues))
	latest := make(map[string]int, len(cues)) // text to its most recent group
	for i, cue := range cues {
		text := cueText(cue)
		if g, ok := latest[text]; ok {
			seen := groups[g].cues
			if (cue.Start - cues[seen[len(seen)-1]].Start).Abs() <= repeatWindow {
				groups[g].cues = append(seen, i)
				continue
			}
		}
		latest[text] = len(groups)
		groups = append(groups, textGroup{text: text, cues: []int{i}})
	}
	return groups
}

// checkWorkload rejects a translation over the per-job limits.
func checkWorkload(groups []textGroup) error {
	chars := 0
	for _, g := range groups {
		chars += utf8.RuneCountInString(g.text)
	}
	if len(groups) > maxTranslateTexts || chars > maxTranslateChars {
		return fmt.Errorf("%w: %d texts and %d characters, limits are %d and %d",
			errTooMuchText, len(groups), chars, maxTranslateTexts, maxTranslateChars)
	}
	return nil
}
