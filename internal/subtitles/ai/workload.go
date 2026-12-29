package ai

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// repeatWindow is how close to its last appearance a repeated text must
	// start to reuse that translation. Typeset signs and karaoke repeat a text
	// many times a second. A short line of dialogue that comes back later can
	// need another wording, so it is translated again.
	repeatWindow = 5 * time.Second

	// maxTranslateTexts and maxTranslateChars bound the source text one job
	// translates, counted once repeats are merged. Context lines and retries
	// come on top. A feature film has about 2,000 lines and 80,000 characters.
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

func cueText(cue SubtitleCue) string {
	return strings.Join(cue.Lines, "\n")
}

// textGroup is one text to translate and the indexes of the cues that show it,
// in input order.
type textGroup struct {
	text string
	cues []int
}

// groupRepeats merges cues that repeat a text within repeatWindow of its
// previous appearance. It compares cues in time order, so cues rotated to the
// playhead merge the same way. Groups, and the cues in each, come back in input
// order, so the playhead still leads.
func groupRepeats(cues []SubtitleCue) []textGroup {
	byStart := make([]int, len(cues))
	for i := range cues {
		byStart[i] = i
	}
	slices.SortStableFunc(byStart, func(a, b int) int { return cmp.Compare(cues[a].Start, cues[b].Start) })

	groups := make([]textGroup, 0, len(cues))
	latest := make(map[string]int, len(cues)) // text to its most recent group
	for _, i := range byStart {
		text := cueText(cues[i])
		if at, ok := latest[text]; ok {
			g := &groups[at]
			if cues[i].Start-cues[g.cues[len(g.cues)-1]].Start <= repeatWindow {
				g.cues = append(g.cues, i)
				continue
			}
		}
		latest[text] = len(groups)
		groups = append(groups, textGroup{text: text, cues: []int{i}})
	}
	for _, g := range groups {
		slices.Sort(g.cues)
	}
	slices.SortFunc(groups, func(a, b textGroup) int { return cmp.Compare(a.cues[0], b.cues[0]) })
	return groups
}

// workload adds up the source text one job translates.
type workload struct{ texts, chars int }

// add counts groups and fails once the job is over the limits.
func (w *workload) add(groups []textGroup) error {
	w.texts += len(groups)
	for _, g := range groups {
		w.chars += utf8.RuneCountInString(g.text)
	}
	if w.texts > maxTranslateTexts || w.chars > maxTranslateChars {
		return fmt.Errorf("%w: %d texts and %d characters, limits are %d and %d",
			errTooMuchText, w.texts, w.chars, maxTranslateTexts, maxTranslateChars)
	}
	return nil
}
