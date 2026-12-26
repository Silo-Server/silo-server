// Package episodeparts tells which episodes are parts of one story, by their
// titles: "The Siege (1)" and "The Siege (2)", or "Pilot, Part One" and
// "Pilot, Part Two".
package episodeparts

import (
	"regexp"
	"strconv"
	"strings"
)

// maxParts is the longest story kept together. A season whose every episode
// is a numbered part of one title is a season, not a story.
const maxParts = 4

// A part number is in brackets at the end, or follows "part" or "pt".
var numbered = regexp.MustCompile(`(?i)^(.*?)[\s,:;–—-]*(?:[(\[]\s*(?:(?:part|pt\.?)\s*)?([0-9]{1,2}|[ivx]{1,4}|one|two|three|four|five)\s*[)\]]|\b(?:part|pt\.?)\s*([0-9]{1,2}|[ivx]{1,4}|one|two|three|four|five))$`)

var words = map[string]int{"one": 1, "two": 2, "three": 3, "four": 4, "five": 5,
	"i": 1, "ii": 2, "iii": 3, "iv": 4, "v": 5, "vi": 6, "vii": 7, "viii": 8, "ix": 9, "x": 10}

// Episode is an episode as its catalog entry names it.
type Episode struct {
	Title          string
	Season, Number int
}

// part splits a title into the story's name and the part's number, 0 when it
// has none or is nothing but a part number.
func part(title string) (string, int) {
	m := numbered.FindStringSubmatch(strings.TrimSpace(title))
	if m == nil || strings.TrimSpace(m[1]) == "" {
		return "", 0
	}
	said := strings.ToLower(m[2] + m[3])
	if n, ok := words[said]; ok {
		return strings.ToLower(strings.TrimSpace(m[1])), n
	}
	n, _ := strconv.Atoi(said) // roman numerals not listed answer 0
	return strings.ToLower(strings.TrimSpace(m[1])), n
}

// Joined answers, for each of a series' episodes in order, whether its story
// goes on in the next one. A story starts at part 1 and its parts follow
// each other in one season.
func Joined(episodes []Episode) []bool {
	joined := make([]bool, len(episodes))
	for start := 0; start < len(episodes); {
		name, n := part(episodes[start].Title)
		end := start
		if n == 1 {
			for end+1 < len(episodes) {
				nextName, nextPart := part(episodes[end+1].Title)
				if nextName != name || nextPart != end+2-start || episodes[end+1].Season != episodes[start].Season ||
					episodes[end+1].Number != episodes[end].Number+1 {
					break
				}
				end++
			}
		}
		if end-start < maxParts {
			for i := start; i < end; i++ {
				joined[i] = true
			}
		}
		start = end + 1
	}
	return joined
}
