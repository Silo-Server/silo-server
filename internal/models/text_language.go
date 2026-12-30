package models

import (
	"cmp"
	"strings"
)

// A base row's title and artwork are treated as being in its default metadata
// language. Its overview and tagline can be in another one, the fallback or
// original language's text a refresh stored for want of any in the row's
// language. The *TextLanguage methods name the language each is written in.

// OverviewTextLanguage is the language the item's overview is written in.
func (m *MediaItem) OverviewTextLanguage() string {
	return textLanguage(m.OverviewLanguage, m.DefaultMetadataLanguage)
}

// TaglineTextLanguage is the language the item's tagline is written in.
func (m *MediaItem) TaglineTextLanguage() string {
	return textLanguage(m.TaglineLanguage, m.DefaultMetadataLanguage)
}

// OverviewTextLanguage is the language the season's overview is written in.
func (s *Season) OverviewTextLanguage() string {
	return textLanguage(s.OverviewLanguage, s.DefaultMetadataLanguage)
}

// OverviewTextLanguage is the language the episode's overview is written in.
func (e *Episode) OverviewTextLanguage() string {
	return textLanguage(e.OverviewLanguage, e.DefaultMetadataLanguage)
}

func textLanguage(own, row string) string {
	return cmp.Or(strings.TrimSpace(own), strings.TrimSpace(row))
}
