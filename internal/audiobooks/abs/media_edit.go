package abs

import (
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	nethtml "golang.org/x/net/html"

	"github.com/Silo-Server/silo-server/internal/models"
)

// bookEditFromPayload reads an Audiobookshelf media payload (PATCH
// /api/items/{id}/media, one entry of POST /api/items/batch/update) as
// Book.updateFromRequest, updateSeriesFromRequest and updateAuthorsFromRequest
// do, against the book as Audiobookshelf shows it, and keeps the changes
// Silo stores. ISBN, ASIN, explicit, abridged and tags have no storage in
// Silo; the item keeps reporting them as before.
func bookEditFromPayload(item *models.MediaItem, payload map[string]any) BookEdit {
	var edit BookEdit
	meta, _ := payload["metadata"].(map[string]any)
	if meta == nil {
		return edit
	}
	current := siloItemToMetadata(item)
	editText(&edit, meta, current)
	if v, ok := stringList(meta["genres"]); ok {
		if v = cleanList(v, false); !slices.Equal(v, current.Genres) {
			edit.Genres = &v
		}
	}
	if v, ok := stringList(meta["narrators"]); ok {
		if v = cleanList(v, true); !slices.Equal(v, current.Narrators) {
			edit.Narrators = &v
		}
	}
	if v, ok := meta["authors"].([]any); ok {
		if names := editedAuthors(current.Authors, v); names != nil {
			edit.Authors = &names
		}
	}
	if v, ok := meta["series"].([]any); ok {
		if series, changed := editedSeries(current.Series, v); changed {
			edit.Series = &series
		}
	}
	return edit
}

// metadataText reads a string field of a media payload as
// Book.updateFromRequest does: a number is read as its string, and null and
// "" clear the field.
func metadataText(meta map[string]any, key string) (value string, sent bool) {
	raw, ok := meta[key]
	if !ok {
		return "", false
	}
	switch v := raw.(type) {
	case nil:
		return "", true
	case string:
		return v, true
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), true
	}
	return "", false
}

// editText adds the payload's changed string fields to edit.
func editText(edit *BookEdit, meta map[string]any, current Metadata) {
	shown := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	if v, ok := metadataText(meta, "title"); ok && strings.TrimSpace(v) != "" && v != current.Title {
		edit.Title = &v
	}
	if v, ok := metadataText(meta, "subtitle"); ok && v != shown(current.Subtitle) {
		edit.Subtitle = &v
	}
	// Compared once both are sanitized, so sending back the description the
	// book shows changes nothing.
	if v, ok := metadataText(meta, fieldDescription); ok {
		if v = sanitizeDescription(v); v != sanitizeDescription(shown(current.Description)) {
			edit.Description = &v
		}
	}
	if v, ok := metadataText(meta, "publisher"); ok && v != shown(current.Publisher) {
		edit.Publisher = &v
	}
	if v, ok := metadataText(meta, "language"); ok && v != shown(current.Language) {
		edit.Language = &v
	}
	if v, ok := metadataText(meta, "publishedYear"); ok && v != shown(current.PublishedYear) {
		if year, valid := publishedYear(v); valid {
			edit.PublishedYear = &year
		}
	}
	if v, ok := metadataText(meta, "publishedDate"); ok && v != shown(current.PublishedDate) {
		if date, valid := publishedDate(v); valid {
			edit.PublishedDate = &date
		}
	}
}

// stringList is v as a list of strings, when it is an array of strings
// only, as Audiobookshelf accepts narrators, genres and tags.
func stringList(v any) ([]string, bool) {
	arr, ok := v.([]any)
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(arr))
	for _, e := range arr {
		s, ok := e.(string)
		if !ok {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

// cleanList trims and drops empty entries. With people true it also drops a
// name that repeats another but for case, since Silo credits a person once.
func cleanList(v []string, people bool) []string {
	out := make([]string, 0, len(v))
	for _, s := range v {
		s = strings.TrimSpace(s)
		if s == "" || (people && slices.ContainsFunc(out, func(o string) bool { return strings.EqualFold(o, s) })) {
			continue
		}
		if !people && slices.Contains(out, s) {
			continue
		}
		out = append(out, s)
	}
	return out
}

// editedAuthors is the book's author list after Audiobookshelf's
// updateAuthorsFromRequest: its authors whose names the request repeats, in
// their order, then the request's other names, compared without case. nil
// when that is the list the book has.
func editedAuthors(current []AuthorObj, sent []any) []string {
	var names []string
	for _, e := range sent {
		obj, _ := e.(map[string]any)
		if name, ok := obj[fieldName].(string); ok {
			if name = strings.TrimSpace(name); name != "" {
				names = append(names, name)
			}
		}
	}
	has := func(list []string, name string) bool {
		return slices.ContainsFunc(list, func(o string) bool { return strings.EqualFold(o, name) })
	}
	out := make([]string, 0, len(names))
	before := make([]string, 0, len(current))
	for _, au := range current {
		before = append(before, au.Name)
		if has(names, au.Name) {
			out = append(out, au.Name)
		}
	}
	for _, name := range names {
		if !has(out, name) {
			out = append(out, name)
		}
	}
	if slices.Equal(out, before) {
		return nil
	}
	return out
}

// editedSeries is the book's series after Audiobookshelf's
// updateSeriesFromRequest, as Silo stores it: one series, the first the
// book keeps, else the first it gains. changed is false when the request is
// not a series list Audiobookshelf accepts (every entry needs a string
// name) or leaves the book's series as they are.
func editedSeries(current []SeriesObj, sent []any) (out []SeriesEdit, changed bool) {
	type entry struct {
		name     string
		sequence *string
	}
	entries := make([]entry, 0, len(sent))
	for _, e := range sent {
		obj, _ := e.(map[string]any)
		name, ok := obj[fieldName].(string)
		if !ok || strings.TrimSpace(name) == "" {
			return nil, false
		}
		var sequence *string
		if s, ok := obj["sequence"].(string); ok {
			sequence = &s
		}
		entries = append(entries, entry{name: name, sequence: sequence})
	}
	var first *SeriesEdit
	for _, se := range current {
		for _, e := range entries {
			if strings.EqualFold(e.name, se.Name) {
				first = &SeriesEdit{Name: se.Name, Sequence: seriesSequence(e.sequence)}
				break
			}
		}
		if first != nil {
			break
		}
	}
	if first == nil && len(entries) > 0 {
		e := entries[0]
		first = &SeriesEdit{Name: strings.TrimSpace(e.name), Sequence: seriesSequence(e.sequence)}
	}
	if first != nil {
		out = []SeriesEdit{*first}
	} else {
		out = []SeriesEdit{}
	}
	var was []SeriesEdit
	if len(current) > 0 {
		was = []SeriesEdit{{Name: current[0].Name, Sequence: seriesSequence(&current[0].Sequence)}}
	}
	return out, !sameSeries(out, was)
}

func sameSeries(a, b []SeriesEdit) bool {
	return slices.EqualFunc(a, b, func(x, y SeriesEdit) bool {
		if x.Name != y.Name || (x.Sequence == nil) != (y.Sequence == nil) {
			return false
		}
		return x.Sequence == nil || *x.Sequence == *y.Sequence
	})
}

// seriesSequence is a series position as Silo stores it, a number; nil for
// none or one that is not a number.
func seriesSequence(s *string) *float64 {
	if s == nil {
		return nil
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(*s), 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return nil
	}
	return &f
}

// publishedYear reads an Audiobookshelf publishedYear as Silo stores it: 0
// clears it, and a value that is not a year has no place to go.
func publishedYear(s string) (int, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, true
	}
	year, err := strconv.Atoi(s)
	if err != nil || year < 1 || year > 9999 {
		return 0, false
	}
	return year, true
}

// publishedDate reads an Audiobookshelf publishedDate as Silo stores it, a
// calendar date: "" clears it, and a value that is not one has no place to
// go.
func publishedDate(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", true
	}
	if _, err := time.Parse(time.DateOnly, s); err != nil {
		return "", false
	}
	return s, true
}

// descriptionTags are the tags Audiobookshelf keeps in a description
// (htmlSanitizer.sanitize); a link keeps href, name and target, and an href
// only with an http, https or mailto scheme.
var descriptionTags = map[string]bool{"p": true, "ol": true, "ul": true, "li": true, "a": true, "strong": true, "em": true, "del": true, "br": true, "b": true, "i": true}

// descriptionLinkAttrs are the attributes a description's link keeps:
// href, name and target.
var descriptionLinkAttrs = []string{"href", fieldName, "target"}

// descriptionDroppedContent are the tags whose content goes with them, as
// sanitize-html drops it.
var descriptionDroppedContent = map[string]bool{"script": true, "style": true, "textarea": true, "option": true, "noscript": true}

// sanitizeDescription keeps a description's allowed tags and their text,
// and drops every other tag but keeps its text, as Audiobookshelf sanitizes a
// description before it stores it.
func sanitizeDescription(s string) string {
	if !strings.ContainsAny(s, "<&") {
		return s
	}
	var b strings.Builder
	z := nethtml.NewTokenizer(strings.NewReader(s))
	skip := ""
	for {
		tt := z.Next()
		if tt == nethtml.ErrorToken {
			return b.String()
		}
		tok := z.Token()
		if skip != "" {
			if tt == nethtml.EndTagToken && tok.Data == skip {
				skip = ""
			}
			continue
		}
		switch tt {
		case nethtml.TextToken:
			b.WriteString(descriptionText.Replace(tok.Data))
		case nethtml.StartTagToken, nethtml.SelfClosingTagToken:
			if descriptionDroppedContent[tok.Data] && tt == nethtml.StartTagToken {
				skip = tok.Data
				continue
			}
			if !descriptionTags[tok.Data] {
				continue
			}
			b.WriteString("<" + tok.Data)
			if tok.Data == "a" {
				for _, attr := range tok.Attr {
					if slices.Contains(descriptionLinkAttrs, attr.Key) && (attr.Key != "href" || allowedHref(attr.Val)) {
						b.WriteString(" " + attr.Key + `="` + descriptionAttr.Replace(attr.Val) + `"`)
					}
				}
			}
			if tok.Data == "br" {
				b.WriteString(" />")
			} else {
				b.WriteString(">")
			}
		case nethtml.EndTagToken:
			if descriptionTags[tok.Data] && tok.Data != "br" {
				b.WriteString("</" + tok.Data + ">")
			}
		}
	}
}

// descriptionText and descriptionAttr escape text and attribute values as
// sanitize-html does.
var (
	descriptionText = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	descriptionAttr = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")
)

func allowedHref(v string) bool {
	v = strings.ToLower(strings.TrimSpace(v))
	return strings.HasPrefix(v, "http:") || strings.HasPrefix(v, "https:") || strings.HasPrefix(v, "mailto:")
}
