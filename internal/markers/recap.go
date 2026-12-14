package markers

import (
	"regexp"

	"github.com/Silo-Server/silo-server/internal/models"
)

// ChromaprintRecapAlgorithm identifies a theme verified against a missing recap.
const ChromaprintRecapAlgorithm = "chromaprint:recap:v5"

const maxLeadingRecapEnd = 180

// The same expression runs in PostgreSQL when listing contributions.
const recapTitlePattern = `^[[:space:]]*([0-9]+[[:space:]]*[.):‐‑‒–—―−-]?[[:space:]]*)?recap[[:space:]]*$`

var recapTitle = regexp.MustCompile("(?i)" + recapTitlePattern)

// LeadingRecapEnd returns the file time at which a named recap before the
// intro ends, including any opening logo, or zero if there is none. Some
// releases omit this prefix but keep the original chapter times.
func LeadingRecapEnd(chapters []models.MediaChapter, introStart float64) float64 {
	for i, chapter := range chapters {
		if !recapTitle.MatchString(chapter.Title) {
			continue
		}
		end := chapter.EndSeconds
		if i+1 < len(chapters) && chapters[i+1].StartSeconds > chapter.StartSeconds {
			end = chapters[i+1].StartSeconds
		}
		if chapter.StartSeconds >= 0 && end > chapter.StartSeconds && end <= maxLeadingRecapEnd && end <= introStart {
			return end
		}
	}
	return 0
}
