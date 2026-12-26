package bookworks

import (
	"cmp"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// titleParts is what two titles are compared by. An edition keeps it, since
// thousands can share an ID and each pair of them is compared.
type titleParts struct {
	of string
	// kind says that the title is not that of one whole book: a set of books, a
	// part of one, or a text about one. extent holds the numbers of the books in
	// the set, or that of the part, where the title gives them.
	kind, extent string
	// telling holds the words that say which book it is, unless the title has no
	// such word, and then all. core holds those that are no number and do not
	// announce one, and numbers the numbers.
	telling, core, numbers []string
	// own is ownTitle for the edition's own series, once that was asked for.
	own *ownTitle
}

var (
	// emptyWords say nothing about which book a title names.
	emptyWords = []string{"the", "a", "an", "unabridged", "abridged", "audiobook", "ebook", "novel", "edition", "dramatized", "adaptation"}
	// volumeWords announce a number.
	volumeWords = []string{"book", "volume", "vol", "part", "pt", "no", "number"}
	// fileWords are what a file is called that nobody gave a title.
	fileWords = []string{"audio", "audiobook", "book", "ebook", "text", "file", "track", "disc", "disk", "cd", "part", "chapter", "scan", "untitled", "unknown"}
	// sameWord holds other spellings of a word, among them the Roman numbers but for
	// the single letters, which are words as well.
	sameWord = map[string]string{
		"vs": "versus",
		"ii": "2", "iii": "3", "iv": "4", "vi": "6", "vii": "7", "viii": "8", "ix": "9", "xi": "11", "xii": "12", "xiii": "13", "xiv": "14", "xv": "15",
	}
)

// The patterns match a title as the database normalizes it: lower case, with a
// space for whatever is no letter or digit, "one" as "1", and without "and".
var (
	// setPattern matches several books sold as one, which often carry the series
	// position of the first.
	setPattern = regexp.MustCompile(`\b(box(ed)? ?sets?|omnibus|bundled?|publisher s pack|[0-9]+ pack|[0-9]+ i?n 1` +
		`|[0-9]+ (books?|novels?|novellas?|story|stories)( [a-z]+){0,4} (set|bundle|collection|pack)|[0-9]+ (books|novels|novellas|stories) in` +
		`|complete( [a-z]+){0,3} (series|saga|trilogy|duology|duet|quartet|collection|story|stories|novels|works|set))\b`)
	// setNamePattern matches what a set is called, and a series too. With the
	// number of a volume the title is that of one book.
	setNamePattern = regexp.MustCompile(`\b(trilogy|duology|collection)\b`)
	volumePattern  = regexp.MustCompile(`\b(book|volume|vol|no|number) [0-9]+\b`)
	// aCollectionPattern matches the subtitle of one book.
	aCollectionPattern = regexp.MustCompile(`\b(collection of|(story|essay|poetry) collection)\b`)
	booksPattern       = regexp.MustCompile(`\b(?:books|volumes|vols|parts|episodes) ([0-9]+)(?: (?:to |through |thru )?([0-9]+))+\b`)
	partOfPattern      = regexp.MustCompile(`\b([0-9]+) of ([0-9]+)\b`)
	partPattern        = regexp.MustCompile(`\b(?:part|pt) ([0-9]+)\b`)
	aboutPattern       = regexp.MustCompile(`\b(summary|study guide|workbook)\b`)

	// rangePattern matches the title as it is written: the normalized "1 5" can
	// be 1-5 or 1.5. A date such as 9-11-01 is no range.
	rangePattern   = regexp.MustCompile(`(?:^|[^0-9.–—/-])([0-9]{1,3}(?:\.[0-9]+)?) ?[-–—] ?([0-9]{1,3}(?:\.[0-9]+)?)(?:$|[^0-9–—/-])`)
	decimalPattern = regexp.MustCompile(`[0-9]+\.[0-9]+`)
)

func splitTitle(normalized, written string) *titleParts {
	kind, extent := titleKind(normalized, written)
	p := &titleParts{of: normalized, kind: kind, extent: extent}
	words := strings.Fields(foldAccents(normalized))
	for i, word := range words {
		words[i] = cmp.Or(sameWord[word], word)
	}
	p.telling = tellingWords(words)
	for _, word := range p.telling {
		switch {
		case isNumber(word):
			p.numbers = append(p.numbers, word)
		case !slices.Contains(volumeWords, word):
			p.core = append(p.core, word)
		}
	}
	return p
}

// titleKind returns "" for the title of one whole book.
func titleKind(normalized, written string) (kind, extent string) {
	if m := rangePattern.FindStringSubmatch(written); m != nil && numberOf(m[1]) < numberOf(m[2]) {
		kind, extent = "set", m[1]+" "+m[2]
	} else if m := booksPattern.FindStringSubmatch(normalized); m != nil {
		kind, extent = "set", m[1]+" "+m[2]
	} else if setPattern.MatchString(normalized) || strings.Contains(strings.ToLower(written), "(complete)") || namesTwoVolumes(normalized) ||
		setNamePattern.MatchString(normalized) && !volumePattern.MatchString(normalized) && !aCollectionPattern.MatchString(normalized) {
		kind = "set"
	}
	if m := partOfPattern.FindStringSubmatch(normalized); m != nil {
		kind, extent = kind+"part", m[1]+" "+m[2]
	} else if m := partPattern.FindStringSubmatch(normalized); m != nil {
		kind, extent = kind+"part", m[1]
	}
	if aboutPattern.MatchString(normalized) {
		kind += "about"
	}
	return kind, extent
}

// rangeAgainstDecimal reports whether the numbers that set gives as a range are one
// number in volume. "Roads 1-4" and "Roads 1.4" have the same normalized title.
func rangeAgainstDecimal(set, volume string) bool {
	m := rangePattern.FindStringSubmatch(set)
	if m == nil {
		return false
	}
	decimal := strconv.FormatFloat(numberOf(m[1]+"."+m[2]), 'f', -1, 64)
	return slices.ContainsFunc(decimalPattern.FindAllString(volume, -1), func(number string) bool {
		return strconv.FormatFloat(numberOf(number), 'f', -1, 64) == decimal
	})
}

// namesTwoVolumes reports whether a title lists volumes by their numbers, as
// "Coast (Book 1) and Harbor (Book 2)" does.
func namesTwoVolumes(normalized string) bool {
	volumes := volumePattern.FindAllString(normalized, -1)
	return slices.ContainsFunc(volumes, func(v string) bool {
		return strings.Fields(v)[0] == strings.Fields(volumes[0])[0] && v != volumes[0]
	})
}

func tellingWords(words []string) []string {
	telling := slices.DeleteFunc(slices.Clone(words), func(word string) bool { return slices.Contains(emptyWords, word) })
	if len(telling) == 0 {
		return words
	}
	return telling
}

func isNumber(word string) bool { return strings.Trim(word, "0123456789") == "" }

func numberOf(s string) float64 {
	n, _ := strconv.ParseFloat(s, 64) // the pattern matched a number
	return n
}

func foldAccents(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		return r
	}, norm.NFD.String(s))
}

// nameWords splits a series or folder name as the database splits a title,
// except that it leaves numbers in words.
func nameWords(name string) []string {
	return strings.FieldsFunc(strings.ToLower(foldAccents(name)), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

func (e *edition) titleParts() *titleParts {
	if e.parts == nil || e.parts.of != e.title {
		e.parts = splitTitle(e.title, e.written)
	}
	return e.parts
}

func subset(a, b []string) bool {
	return !slices.ContainsFunc(a, func(word string) bool { return !slices.Contains(b, word) })
}

func sameWords(a, b []string) bool { return subset(a, b) && subset(b, a) }

// unrelatedTitles reports whether each of two titles has a word that the other
// lacks, which an empty one does not. The titles of one book differ by a
// subtitle, the name of its series or a word such as "unabridged"; a translation
// has an ISBN of its own.
func unrelatedTitles(a, b *edition) bool {
	x, y := a.titleParts().telling, b.titleParts().telling
	return !subset(x, y) && !subset(y, x)
}

// differentVolumes reports whether two titles differ in nothing but their
// numbers, other than the position of either in its series.
func differentVolumes(a, b *edition) bool {
	x, y := a.titleParts(), b.titleParts()
	if !sameWords(x.core, y.core) {
		return false
	}
	beyondPosition := func(numbers []string) []string {
		for _, position := range []*float64{a.seriesIndex, b.seriesIndex} {
			if position == nil {
				continue
			}
			known := strings.Split(strconv.FormatFloat(*position, 'f', -1, 64), ".")
			for i := 0; i+len(known) <= len(numbers); i++ {
				if slices.Equal(numbers[i:i+len(known)], known) {
					numbers = slices.Concat(numbers[:i], numbers[i+len(known):])
					break
				}
			}
		}
		return numbers
	}
	return !slices.Equal(beyondPosition(x.numbers), beyondPosition(y.numbers))
}

// titlesAgree reports whether two titles say that they name one book. Apart from
// the name of a series and its numbers they have the same words, or one goes on
// with a subtitle; or one has all words of the other. A title that is only the name
// of a series agrees with no other.
func titlesAgree(a, b *edition) bool {
	x, y := a.ownTitle(b.series), b.ownTitle(a.series)
	if sameWords(x.words, y.words) {
		return true
	}
	if x.onlySeries || y.onlySeries {
		return false
	}
	n := min(len(x.words), len(y.words))
	return slices.Equal(x.words[:n], y.words[:n]) || !unrelatedTitles(a, b)
}

// ownTitle holds the telling words of a title without the names of its series and
// without the numbers of volumes. A title that has nothing else keeps the name, and
// onlySeries says so.
type ownTitle struct {
	words      []string
	onlySeries bool
}

// ownTitle leaves out the name of the edition's series, and of another one.
func (e *edition) ownTitle(otherSeries string) ownTitle {
	parts := e.titleParts()
	if otherSeries == e.series || otherSeries == "" {
		if parts.own == nil {
			parts.own = new(withoutSeries(parts.telling, e.series))
		}
		return *parts.own
	}
	return withoutSeries(parts.telling, e.series, otherSeries)
}

func withoutSeries(words []string, series ...string) ownTitle {
	var names []string
	for _, s := range series {
		name := withoutVolumes(tellingWords(nameWords(s)))
		names = append(names, nameWords(s)...)
		for i := 0; len(name) > 0 && i+len(name) <= len(words); i++ {
			if rest := slices.Concat(words[:i], words[i+len(name):]); slices.Equal(words[i:i+len(name)], name) && len(withoutVolumes(rest)) > 0 {
				words = rest
				break
			}
		}
	}
	if own := withoutVolumes(words); len(own) > 0 {
		words = own
	}
	return ownTitle{words: words, onlySeries: subset(words, names)}
}

// withoutVolumes leaves out what places a title in its series: "Book 1" and the
// word "series".
func withoutVolumes(words []string) (own []string) {
	for i := 0; i < len(words); i++ {
		switch {
		case slices.Contains(volumeWords, words[i]) && i+1 < len(words) && isNumber(words[i+1]):
			i++
		case words[i] != "series":
			own = append(own, words[i])
		}
	}
	return own
}

// namedIn returns the edition with the name of its folder for a title, when its
// own is only what a file is called, such as "audio" or "Track 01".
func (e *edition) namedIn(folder string) *edition {
	if slices.ContainsFunc(nameWords(e.title), func(word string) bool { return !isNumber(word) && !slices.Contains(fileWords, word) }) {
		return e
	}
	named := *e
	named.title, named.written, named.parts = strings.Join(nameWords(folder), " "), folder, nil
	return &named
}
