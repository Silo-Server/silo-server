package scanner

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/bookid"
	"github.com/Silo-Server/silo-server/internal/fspath"
)

// This file reads a book's metadata from its path the way Audiobookshelf
// 2.38 does (server/utils/scandir.js getBookDataFromDir, and the name parsing
// in server/utils/parsers/parseNameString.js and parseFullName.js), so a book
// whose tags leave a field empty gets what Audiobookshelf would show. The
// scanner applies it as a fallback below the tags: see
// docs/architecture/audiobook-metadata.md.

// audiobookPathMetadata is what a book's path relative to its library root
// says about it.
type audiobookPathMetadata struct {
	Title          string
	Authors        []string
	Narrators      []string
	Series         string
	SeriesSequence string
	Year           int
	ASIN           string
}

// The name word lists are parseFullName's, word for word.
//
//nolint:goconst // A particle appears in several lists, as in parseFullName.
var (
	// audiobookPathASINRE matches " [B0015T963C]"; Audiobookshelf also
	// requires a space or the end after it, which audiobookPathASIN checks.
	audiobookPathASINRE      = regexp.MustCompile(`(?: |^)\[([A-Z0-9]{10})\]`)
	audiobookPathNarratorRE  = regexp.MustCompile(`^(.*) \{(.*)\}$`)
	audiobookPathSequenceRE  = regexp.MustCompile(`(?i)^(vol\.? |volume |book )?(\d{0,3}(?:\.\d{1,2})?)(\.?)(?: (.*))?$`)
	audiobookPathYearRE      = regexp.MustCompile(`^ *\(?([0-9]{4})\)? * - *(.+)`)
	audiobookPathCJKRE       = regexp.MustCompile(`[\x{4e00}-\x{9fff}\x{3040}-\x{30ff}\x{31f0}-\x{31ff}]`)
	audiobookPathNicknameRE  = regexp.MustCompile(`\s(?:[‘’']([^‘’']+)[‘’']|[“”"]([^“”"]+)[“”"]|\[([^\]]+)\]|\(([^\)]+)\)),?\s`)
	audiobookPathNameSuffix  = []string{"esq", "esquire", "jr", "jnr", "sr", "snr", "2", "ii", "iii", "iv", "md", "phd", "j.d.", "ll.m.", "m.d.", "d.o.", "d.c.", "p.c.", "ph.d."}
	audiobookPathNamePrefix  = []string{"ab", "bar", "bin", "da", "dal", "de", "de la", "del", "della", "der", "di", "du", "ibn", "l'", "la", "le", "san", "st", "st.", "ste", "ter", "van", "van de", "van der", "van den", "vel", "ver", "vere", "von"}
	audiobookPathNameTitle   = []string{"dr", "miss", "mr", "mrs", "ms", "prof", "sir", "frau", "herr", "hr", "monsieur", "captain", "doctor", "judge", "officer", "professor", "ind", "misc", "mx"}
	audiobookPathNameJoiner  = []string{"&", "and", "et", "e", "of", "the", "und", "y"}
	audiobookPathNameKeepCap = []string{"e", "y", "av", "af", "da", "dal", "de", "del", "der", "di", "la", "le", "van", "der", "den", "vel", "von", "II", "III", "IV", "J.D.", "LL.M.", "M.D.", "D.O.", "D.C.", "Ph.D."}
)

// audiobookBookPath returns the book root's path below the deepest configured
// library root that holds it, with / separators, as Audiobookshelf's relPath.
// A root no library root holds is read by its own name alone.
func audiobookBookPath(bookRoot string, libraryRoots []string) string {
	bookRoot = filepath.Clean(bookRoot)
	best := ""
	for _, root := range libraryRoots {
		if root = cleanAudiobookRoot(root); root != "" && len(root) > len(best) && pathWithinAnyRoot(bookRoot, []string{root}) {
			best = root
		}
	}
	rel := filepath.Base(bookRoot)
	if best != "" {
		if r, err := filepath.Rel(best, bookRoot); err == nil && r != "." {
			rel = r
		}
	}
	return fspath.Display(filepath.ToSlash(rel))
}

// parseAudiobookPath reads a book folder's path relative to its library root
// (getBookDataFromDir): the last folder names the book, the one above it the
// author, and with a third the middle one is the series:
// Author/Series/Title. Deeper folders are ignored. The title folder gives up,
// in this order, Silo's work id tags ("{openlibrary-OL45804W}"), an "[ASIN]", a trailing "{Narrator}", the series position
// (only below a series folder), and a leading "1995 - " or "(1995) - " year.
// Audiobookshelf's optional subtitle split is off by default and Silo has no
// subtitle, so " - Subtitle" stays in the title.
func parseAudiobookPath(relPath string) audiobookPathMetadata {
	dirs := strings.Split(relPath, "/")
	titleFolder := dirs[len(dirs)-1]
	dirs = dirs[:len(dirs)-1]
	var series, author string
	// Like Audiobookshelf, a library laid out Genre/Author/Title reads the
	// genre as the author and the author as the series.
	if len(dirs) > 1 {
		series = dirs[len(dirs)-1]
		dirs = dirs[:len(dirs)-1]
	}
	if len(dirs) > 0 {
		author = dirs[len(dirs)-1]
	}

	// Taken first, so a work id tag is never read as the {Narrator}.
	rest, _ := bookid.CutWorkTags(titleFolder)
	rest, asin := audiobookPathASIN(rest)
	rest, narrators := audiobookPathNarrators(rest)
	var sequence string
	if series != "" {
		rest, sequence = audiobookPathSequence(rest)
	}
	rest, year := audiobookPathYear(rest)
	return audiobookPathMetadata{
		Title:          rest,
		Authors:        parseAudiobookPathNames(author),
		Narrators:      parseAudiobookPathNames(narrators),
		Series:         series,
		SeriesSequence: sequence,
		Year:           year,
		ASIN:           asin,
	}
}

// AudiobookPathTitleYear returns the title and the published year that a
// book folder's path relative to its library root gives (getBookDataFromDir's
// title and publishedYear), the year as the four digits written or "".
func AudiobookPathTitleYear(relPath string) (title, year string) {
	m := parseAudiobookPath(relPath)
	if m.Year > 0 {
		year = fmt.Sprintf("%04d", m.Year)
	}
	return m.Title, year
}

// audiobookPathASIN takes the first "[ASIN]" that stands alone (getASIN).
func audiobookPathASIN(folder string) (string, string) {
	for _, m := range audiobookPathASINRE.FindAllStringSubmatchIndex(folder, -1) {
		if m[1] == len(folder) || folder[m[1]] == ' ' {
			return strings.TrimSpace(folder[:m[0]] + folder[m[1]:]), folder[m[2]:m[3]]
		}
	}
	return strings.TrimSpace(folder), ""
}

// audiobookPathNarrators takes a trailing " {Narrator}" (getNarrator).
func audiobookPathNarrators(folder string) (string, string) {
	if m := audiobookPathNarratorRE.FindStringSubmatch(folder); m != nil {
		return m[1], m[2]
	}
	return folder, ""
}

// audiobookPathSequence takes the series position from the first " - "
// piece that is one (getSequence): "1", "0.5", "Vol. 3", "Volume 12.",
// "Book 2", or "6. Title". A number followed by words without a label or a
// dot is a title ("101 Dalmatians"). The position is written as a number,
// so "01" reads "1".
func audiobookPathSequence(folder string) (string, string) {
	parts := strings.Split(folder, " - ")
	for i, part := range parts {
		m := audiobookPathSequenceRE.FindStringSubmatch(part)
		if m == nil {
			continue
		}
		label, number, dot, suffix := m[1], m[2], m[3], m[4]
		if suffix != "" && label == "" && dot == "" {
			continue
		}
		sequence := "0"
		if f, err := strconv.ParseFloat(number, 64); err == nil {
			sequence = strconv.FormatFloat(f, 'f', -1, 64)
		}
		if suffix == "" {
			parts = slices.Delete(parts, i, i+1)
		} else {
			parts[i] = suffix
		}
		return strings.Join(parts, " - "), sequence
	}
	return folder, ""
}

// audiobookPathYear takes a leading "1995 - " or "(1995) - " (getPublishedYear).
func audiobookPathYear(folder string) (string, int) {
	m := audiobookPathYearRE.FindStringSubmatch(folder)
	if m == nil {
		return folder, 0
	}
	year, _ := strconv.Atoi(m[1])
	return m[2], year
}

// parseAudiobookPathNames splits a folder's people (parseNameString.parse):
// "A & B", "A and B", "A; B", "A, B", and "Last, First" pairs when the first
// comma-separated piece is a last name alone. Each name is read as
// parseFullName reads it, which drops titles ("Dr."), suffixes ("Jr."), and
// nicknames, and fixes the case of an all-upper or all-lower name.
func parseAudiobookPathNames(names string) []string {
	if names == "" {
		return nil
	}
	var split []string
	splitOn := func(sep string) {
		for _, piece := range strings.Split(names, sep) {
			split = append(split, strings.Split(piece, ",")...)
		}
	}
	switch {
	case strings.Contains(names, "&"):
		splitOn("&")
	case strings.Contains(names, " and "):
		splitOn(" and ")
	case strings.Contains(names, ";"):
		splitOn(";")
	default:
		split = strings.Split(names, ",")
	}
	for i := range split {
		split[i] = strings.TrimSpace(split[i])
	}
	if audiobookPathCJKRE.MatchString(split[0]) {
		return dedupeAudiobookPathNames(split)
	}

	var out []string
	switch {
	case len(split) == 1:
		out = append(out, audiobookPathPersonName(names))
	case strings.Contains(names, ",") && audiobookPathIsLastName(split[0]):
		if len(split)%2 != 0 {
			split = split[:len(split)-1]
		}
		for i := 0; i+1 < len(split); i += 2 {
			out = append(out, joinAudiobookPathName(split[i+1], split[i]))
		}
	default:
		for _, piece := range split {
			out = append(out, audiobookPathPersonName(piece))
		}
	}
	return dedupeAudiobookPathNames(out)
}

// audiobookPathPersonName returns one name as "First Middle Last".
func audiobookPathPersonName(name string) string {
	first, middle, last := parseAudiobookPathFullName(name)
	if first != "" && middle != "" {
		first += " " + middle
	}
	return joinAudiobookPathName(first, last)
}

func joinAudiobookPathName(first, last string) string {
	if first == "" {
		return last
	}
	return first + " " + last
}

// audiobookPathIsLastName reports whether a piece of a comma-separated list
// is a last name alone, so the list reads "Last, First" (checkIsALastName).
func audiobookPathIsLastName(name string) bool {
	if !strings.Contains(name, " ") {
		return true
	}
	first, _, _ := parseAudiobookPathFullName(name)
	return first == ""
}

func dedupeAudiobookPathNames(names []string) []string {
	var out []string
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// parseAudiobookPathFullName ports parseFullName with its default options for
// the comma-free names parseAudiobookPathNames passes it.
func parseAudiobookPathFullName(name string) (first, middle, last string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", "", ""
	}
	fixCase := name == strings.ToUpper(name) || name == strings.ToLower(name)
	for _, nick := range audiobookPathNicknameRE.FindAllString(" "+name+" ", -1) {
		name = strings.TrimSpace(strings.Replace(" "+name+" ", nick, " ", 1))
	}
	if name == "" {
		return "", "", ""
	}
	parts := strings.Fields(name)
	for i := len(parts) - 1; i > 0; i-- {
		if audiobookPathNameListed(audiobookPathNameSuffix, parts[i]) {
			parts = slices.Delete(parts, i, i+1)
		}
	}
	for i := len(parts) - 1; i >= 0; i-- {
		if audiobookPathNameListed(audiobookPathNameTitle, parts[i]) {
			parts = slices.Delete(parts, i, i+1)
		}
	}
	if len(parts) == 0 {
		return "", "", ""
	}
	for i := len(parts) - 2; i >= 0; i-- {
		if slices.Contains(audiobookPathNamePrefix, strings.ToLower(parts[i])) {
			parts[i] += " " + parts[i+1]
			parts = slices.Delete(parts, i+1, i+2)
		}
	}
	for i := len(parts) - 3; i >= 0; i-- {
		if slices.Contains(audiobookPathNameJoiner, strings.ToLower(parts[i+1])) {
			parts[i] += " " + parts[i+1] + " " + parts[i+2]
			parts = slices.Delete(parts, i+1, i+3)
			i--
		}
	}
	last, parts = parts[len(parts)-1], parts[:len(parts)-1]
	if len(parts) > 0 {
		first, middle = parts[0], strings.Join(parts[1:], " ")
	}
	if fixCase {
		first, middle, last = fixAudiobookPathNameCase(first), fixAudiobookPathNameCase(middle), fixAudiobookPathNameCase(last)
	}
	return first, middle, last
}

// audiobookPathNameListed matches a name part, with or without a final dot,
// against a lower-case list.
func audiobookPathNameListed(list []string, part string) bool {
	check := strings.ToLower(strings.TrimSuffix(part, "."))
	return slices.Contains(list, check) || slices.Contains(list, check+".")
}

// fixAudiobookPathNameCase recases one part of an all-upper or all-lower name
// word by word as parseFullName does: listed particles and degrees keep their
// listed form, initials are upper case, "O'NEIL" becomes "O'Neil", and other
// words are title case.
func fixAudiobookPathNameCase(value string) string {
	if value == "" {
		return ""
	}
	words := strings.Split(value, " ")
	for j, word := range words {
		lower := strings.ToLower(word)
		if k := slices.IndexFunc(audiobookPathNameKeepCap, func(s string) bool { return strings.ToLower(s) == lower }); k >= 0 {
			words[j] = audiobookPathNameKeepCap[k]
			continue
		}
		r := []rune(word)
		if len(r) == 0 {
			continue
		}
		switch {
		case len(r) == 1:
			words[j] = strings.ToUpper(word)
		case len(r) > 2 && string(r[0]) == strings.ToUpper(string(r[0])) &&
			string(r[1]) == strings.ToLower(string(r[1])) && string(r[2:]) == strings.ToUpper(string(r[2:])):
			words[j] = string(r[:3]) + strings.ToLower(string(r[3:]))
		default:
			words[j] = strings.ToUpper(string(r[:1])) + strings.ToLower(string(r[1:]))
		}
	}
	return strings.Join(words, " ")
}
