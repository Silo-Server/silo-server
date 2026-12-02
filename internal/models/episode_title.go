package models

import (
	"strconv"
	"strings"
)

// DisplayTitle is the episode's title, or "Episode N" when it has none, the
// title the catalog's episode reads show for an untitled episode.
func (e *Episode) DisplayTitle() string {
	if strings.TrimSpace(e.Title) == "" {
		return "Episode " + strconv.Itoa(e.EpisodeNumber)
	}
	return e.Title
}
