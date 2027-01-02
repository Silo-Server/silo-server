package livetv

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// A playlist can stamp one guide id onto many unrelated channels. A guide
// id that several channels of one live source share is trusted only for
// the channels whose names resemble the guide channel; the others are left
// unmatched (GuideMatchSharedID), never matched to something else. Copies
// of one channel (quality, backup, a feed an hour later, a region) keep it.
// A wrong schedule is worse than none: wherever a name gives no evidence,
// the channel loses the shared id.
//
// A name is read (parseName) as its words, its numbers and its raw tokens,
// after dropping accents, case, symbols, punctuation, a known region or
// language prefix, bracketed tags and quality tags. Filler words ("tv",
// "channel") are left out of the words, and split off a word they are
// written onto ("HBKTV"); generic words ("news", "sports", "east") stay in
// them but are not evidence on their own. A short code before a colon that
// no list knows ("XXX: ") may be a region or a brand: names are compared
// as written, then without it.
//
// A channel resembles one of the names its guide channel offers (its
// display names, or its key when they give no words) when the two are the
// same name, its words weak or not ("Channel 7"); when one is the other
// with words after it ("Channel 7 Capital", "Zed Channel East"), the
// shorter saying something on its own; when the two share a distinctive
// word and more than half of the longer list of words, or one list holds
// the other; when their words differ only by regional ones; when they read
// the same run together ("Toon Town", "ToonTown"); when one is the
// initials of the other ("BNN", "Beta News Network"), or those initials
// followed by its last words ("GAF Family", "Great Alpine Family"); or,
// for scripts written without spaces, when one holds more than half of the
// other. A generic word's plural is read as the word ("Movies", "Movie").
// Two names whose numbers have none in common do not resemble ("Gamma 1",
// "Gamma 2"). A name with no words resembles only a name whose
// numbers, or whose raw tokens, are the same ("Channel 4", "Channel Four").
//
// A channel whose words share no script with anything its guide channel
// offers (or whose guide channel offers nothing to read) cannot be judged
// against it. Such channels keep the id only as copies of one another: the
// largest group of two or more of them with the same words, when no other
// group is as large. So "星光电影" and "星光电影 HD" keep a guide channel
// named in another script, and fifty-seven unrelated names stamped with
// one do not. A transliterated name alone ("Novosti Goroda" against a
// guide channel named in Cyrillic) loses it, and is mapped by hand.

// minSharedGroup is how many channels of a source on one guide channel
// make the id "shared": two, since a channel and its copy are already two
// names to check, and the cost is a comparison of names.
const minSharedGroup = 2

// guideTagWords are quality and variant tags, which say nothing of which
// channel a name is: dropped everywhere.
var guideTagWords = map[string]bool{
	"hd": true, "fhd": true, "uhd": true, "sd": true, "hq": true, "lq": true, "4k": true, "8k": true, "hdr": true,
	"hevc": true, "h264": true, "h265": true, "avc": true, "1080p": true, "1080i": true, "720p": true, "2160p": true,
	"50fps": true, "60fps": true, "backup": true, "alt": true, "raw": true, "vip": true,
	// High and low bitrate feeds of one channel.
	"hb": true, "lb": true,
}

// guideFillerWords are words a name carries around what it is: left out of
// its words, kept in its raw tokens (and so in its initials).
var guideFillerWords = map[string]bool{
	"the": true, "tv": true, "channel": true, "network": true, "television": true, "live": true, "official": true,
	"and": true, "of": true,
	// An event's "Team A vs. Team B": the teams tell events apart.
	"vs": true, "v": true, "versus": true,
}

// guideGenericWords are words many unrelated channels carry: a category, a
// direction, a scope. They count towards an overlap but are never the
// evidence of one: "Beta News" does not resemble "Alpha News".
var guideGenericWords = map[string]bool{
	"news": true, "sports": true, "sport": true, "east": true, "west": true, "north": true, "south": true,
	"central": true, "movies": true, "movie": true, "cinema": true, "films": true, "film": true, "kids": true,
	"music": true, "comedy": true, "drama": true, "action": true, "family": true, "plus": true, "world": true,
	"local": true, "national": true, "international": true, "weather": true, "info": true, "classic": true,
	"classics": true, "series": true, "entertainment": true, "documentary": true, "docs": true, "history": true,
	"nature": true, "science": true, "food": true, "travel": true, "life": true, "style": true, "business": true,
	"radio": true, "extra": true, "max": true, "premium": true, "prime": true, "select": true, "gold": true,
	"city": true, "today": true, "now": true, "events": true, "event": true,
}

// guideRegionalWords are the generic words that tell a channel's regional
// feeds apart ("Alpha East", "Alpha West", "Alpha City"): two names whose
// distinctive words are the same, and whose other words are only these,
// are one channel's feeds. A category word ("news", "cinema") tells two
// channels of one brand apart, and is not one of them.
var guideRegionalWords = map[string]bool{
	"east": true, "west": true, "north": true, "south": true, "central": true, "city": true, "local": true,
	"national": true, "international": true, "pacific": true, "atlantic": true, "mountain": true, "coast": true,
	"region": true, "regional": true,
}

// guideRegionCodes are country, language and region codes a playlist puts
// before a name ("US: ", "UK | ", "|FR| ", "US - EN - "). Only these are
// dropped as a prefix: a short brand ("BNN: News") stays.
var guideRegionCodes = func() map[string]bool {
	out := map[string]bool{}
	for _, c := range strings.Fields(`us usa uk gb ca can au aus nz ie fr de ger at ch it ita es spa pt por br mx ar cl co
		pe ve nl be lu dk se no fi is pl cz sk hu ro bg gr tr ru ua rs hr si ba mk al lt lv ee il ae uae sa ksa qa kw eg
		ma dz tn in pk bd lk cn hk tw jp kr th vn ph sg za ng ke en eng fre arb latam lat arab asia afr eu int intl
		mex col arg chl per ven bra esp fra deu ita prt nld bel che aut swe nor dnk fin pol cze svk hun rou bgr grc tur rus
		ukr srb hrv svn bih alb isr sau are qat kwt egy mar dza tun ind pak bgd chn hkg twn jpn kor tha vnm phl sgp zaf nga ken
		gbr irl nzl ger spa por ned den`) {
		out[c] = true
	}
	return out
}()

// glued are quality tags written onto a word ("ToonHD", "ZXHD").
var gluedTags = []string{"fhd", "uhd", "hd", "4k"}

// gluedFiller are filler words written onto a word ("ZapTV", "HBKTV").
var gluedFiller = []string{"tv"}

// spelledNumbers are numbers written out, read as their digits.
var spelledNumbers = map[string]string{
	"one": "1", "two": "2", "three": "3", "four": "4", "five": "5", "six": "6", "seven": "7", "eight": "8",
	"nine": "9", "ten": "10",
}

// parsedName is a name as resemblance reads it.
type parsedName struct {
	// words are its words, each once, in the order they came.
	words []string
	// numbers are its numbers, each once.
	numbers []string
	// raw is every token but quality tags and numbers, in order: what a name
	// with no words is compared by, and what its initials are of.
	raw []string
	// core is every token but quality tags, numbers and filler included, in
	// order, run together: the name itself, so that "Channel 7" is
	// "Channel 7" though both of its words are weak, and "Zap TV" is
	// "ZapTV".
	core string
	// coreTokens starts the backing array for all four lists. Its full
	// capacity spans them all, including any overlap (see internName).
	coreTokens []string
	// scripts are the scripts its words are written in.
	scripts scriptSet
	// code is that code, "" for a name with none.
	code string
	// bare is the name read without a short code before a colon or a bar
	// that no list knows ("xxx: zed channel"), nil for a name with none:
	// the code may be a region ("qqq: tv one") or a brand ("bnn: news"),
	// so names are compared both ways.
	bare *parsedName
}

// foldName is a name without accents or symbols, case folded. Most names
// are ASCII, which needs no more than lower case. A cases.Caser is not
// safe to share between goroutines (two guide sources may match at once):
// each name gets its own.
func foldName(name string) string {
	ascii := true
	for i := range len(name) {
		if name[i] >= utf8.RuneSelf {
			ascii = false
			break
		}
	}
	if ascii {
		return strings.ToLower(name)
	}
	var b strings.Builder
	for _, r := range norm.NFKD.String(strings.Map(func(r rune) rune {
		if unicode.Is(unicode.So, r) {
			// "™", "®": compatibility decomposition would spell them out.
			return -1
		}
		return r
	}, name)) {
		if !unicode.Is(unicode.Mn, r) {
			b.WriteRune(r)
		}
	}
	return cases.Fold().String(b.String())
}

// parseName reads a name.
func parseName(name string) parsedName {
	s := dropBracketed(dropRegionPrefix(foldName(name)))
	// A channel number by itself is a common second display name.
	if isNumber(s) {
		n := []string{s}
		return parsedName{numbers: n, coreTokens: n, core: s}
	}
	// A short token before a colon or a bar that no list knows ("qqq: tv
	// one") is most likely a region, though it may be a brand: the core is
	// read without it, its words keep it, and its bare reading has none of
	// it.
	prefixed := false
	if t := strings.TrimLeft(s, " |"); len(t) > 0 {
		if i := strings.IndexAny(t, ":|"); i >= 2 && i <= 3 && isASCIILetters(strings.TrimSpace(t[:i])) {
			prefixed = true
		}
	}
	var buf [8]string
	tokens := appendTokens(buf[:0], s)
	p := readTokens(tokens, prefixed)
	if prefixed {
		bare := readTokens(tokens[1:], false)
		p.code, p.bare = tokens[0], &bare
	}
	return p
}

// tokensOf splits a folded name into its tokens.
func tokensOf(s string) []string {
	return appendTokens(nil, s)
}

func appendTokens(tokens []string, s string) []string {
	for w := range strings.FieldsFuncSeq(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		w, glued := unglue(w)
		if n, ok := spelledNumbers[w]; ok {
			w = n
		}
		tokens = append(tokens, w)
		if glued != "" {
			tokens = append(tokens, glued)
		}
	}
	return tokens
}

// readTokens reads a name's tokens, the first left out of its core when
// it is a code before the name.
func readTokens(tokens []string, coded bool) parsedName {
	var buf [4][8]string
	words, numbers, raw, core := buf[0][:0], buf[1][:0], buf[2][:0], buf[3][:0]
	var scripts scriptSet
	for i, w := range tokens {
		if guideTagWords[w] {
			continue
		}
		if !coded || i > 0 {
			core = append(core, w)
		}
		if isNumber(w) {
			if !slices.Contains(numbers, w) {
				numbers = append(numbers, w)
			}
		} else {
			raw = append(raw, w)
			if one := singular(w); !guideFillerWords[w] && !slices.Contains(words, one) {
				words = append(words, one)
				scripts |= scriptOf(w)
			}
		}
	}
	return packName(words, numbers, raw, core, scripts)
}

// packName copies the parser's temporary lists into one backing array.
func packName(words, numbers, raw, core []string, scripts scriptSet) parsedName {
	p := parsedName{scripts: scripts, core: strings.Join(core, "")}
	// In "The Alpha TV Network 7", raw and numbers split the core.
	// When the words are unchanged, they can share raw too.
	r := len(raw)
	if r+len(numbers) == len(core) && slices.Equal(raw, core[:r]) && slices.Equal(numbers, core[r:]) {
		if slices.Equal(words, raw) {
			p.coreTokens = make([]string, len(core))
			p.words = p.coreTokens[:r:r]
		} else {
			all := make([]string, len(core)+len(words))
			p.coreTokens, p.words = all[:len(core)], all[len(core):]
			copy(p.words, words)
		}
		copy(p.coreTokens, core)
		p.raw, p.numbers = p.coreTokens[:r:r], p.coreTokens[r:len(core):len(core)]
		return p
	}
	// Otherwise pack the other lists behind it in the same allocation.
	all := make([]string, 0, len(core)+len(words)+len(numbers)+len(raw))
	all = append(all, core...)
	p.coreTokens = all
	take := func(list []string) []string {
		start := len(all)
		all = append(all, list...)
		return all[start:len(all):len(all)]
	}
	p.words, p.numbers, p.raw = take(words), take(numbers), take(raw)
	return p
}

// dropRegionPrefix drops up to three leading region or language codes:
// "us: ", "uk | ", "|fr| ", "us - en - ", and a code before the name with
// only a space ("uk tv one"), as guides write them.
func dropRegionPrefix(s string) string {
	for range 3 {
		t := strings.TrimLeft(strings.TrimSpace(s), "|")
		i, width := strings.IndexAny(t, ":|"), 1
		if dash := strings.Index(t, " - "); dash > 0 && (i < 0 || dash < i) {
			i, width = dash, len(" - ")
		}
		if i <= 0 || !guideRegionCodes[strings.TrimSpace(t[:i])] {
			code, rest, spaced := strings.Cut(t, " ")
			if !spaced || !guideRegionCodes[code] || strings.TrimSpace(rest) == "" || strings.ContainsAny(code, ":|") {
				return s
			}
			s = rest
			continue
		}
		s = t[i+width:]
	}
	return s
}

// dropBracketed drops what brackets enclose: "(backup)", "[East]".
func dropBracketed(s string) string {
	if !strings.ContainsAny(s, "()[]{}") {
		return s
	}
	var b strings.Builder
	depth := 0
	for _, r := range s {
		switch r {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}

// unglue drops a quality tag written onto a word ("ToonHD"), and splits
// off a filler word written onto one ("HBKTV"): the word, and the filler
// word as a token of its own, or "".
func unglue(w string) (string, string) {
	glued := func(stem string) bool {
		return len(stem) >= 2 && strings.IndexFunc(stem, unicode.IsLetter) >= 0 && isASCIIWord(stem)
	}
	for _, tag := range gluedTags {
		if stem := strings.TrimSuffix(w, tag); stem != w && glued(stem) {
			w = stem
			break
		}
	}
	for _, filler := range gluedFiller {
		if stem := strings.TrimSuffix(w, filler); stem != w && glued(stem) {
			return stem, filler
		}
	}
	return w, ""
}

func isNumber(w string) bool {
	return w != "" && strings.IndexFunc(w, func(r rune) bool { return !unicode.IsDigit(r) }) < 0
}

func isASCIIWord(w string) bool {
	return strings.IndexFunc(w, func(r rune) bool { return r >= utf8.RuneSelf }) < 0
}

// scriptSet is a set of scripts, one bit each.
type scriptSet uint16

const (
	scriptLatin scriptSet = 1 << iota
	scriptCyrillic
	scriptGreek
	scriptArabic
	scriptHebrew
	scriptHangul
	scriptDevanagari
	scriptGeorgian
	scriptArmenian
	scriptHan // with Hiragana and Katakana
	scriptThai
	scriptLao
	scriptKhmer
	scriptMyanmar
	scriptOther
)

// unspacedScripts are written without spaces between words: a name in one
// is one token, and resembles another that holds it.
const unspacedScripts = scriptHan | scriptThai | scriptLao | scriptKhmer | scriptMyanmar

var scriptTables = []struct {
	set   scriptSet
	table *unicode.RangeTable
}{
	{scriptLatin, unicode.Latin}, {scriptCyrillic, unicode.Cyrillic}, {scriptGreek, unicode.Greek},
	{scriptArabic, unicode.Arabic}, {scriptHebrew, unicode.Hebrew}, {scriptHangul, unicode.Hangul},
	{scriptDevanagari, unicode.Devanagari}, {scriptGeorgian, unicode.Georgian}, {scriptArmenian, unicode.Armenian},
	{scriptHan, unicode.Han}, {scriptHan, unicode.Hiragana}, {scriptHan, unicode.Katakana},
	{scriptThai, unicode.Thai}, {scriptLao, unicode.Lao}, {scriptKhmer, unicode.Khmer}, {scriptMyanmar, unicode.Myanmar},
}

// scriptOf is the scripts of a word's letters; none for a word of digits.
func scriptOf(w string) scriptSet {
	var out scriptSet
	for _, r := range w {
		if !unicode.IsLetter(r) {
			continue
		}
		found := scriptOther
		for _, t := range scriptTables {
			if unicode.Is(t.table, r) {
				found = t.set
				break
			}
		}
		out |= found
	}
	return out
}

// onlyUnspaced reports whether every letter of the words is of a script
// written without spaces.
func onlyUnspaced(p parsedName) bool {
	return p.scripts != 0 && p.scripts&^unspacedScripts == 0
}

// resemble compares two names with words: comparable when they share a
// script, similar as the rules above say. A name with a code before it
// that no list knows is compared as written, then without the code.
func resemble(a, b parsedName) (sameScript, similar bool) {
	if a.code != "" && b.code != "" && a.code != b.code && onlyGeneric(*a.bare) && onlyGeneric(*b.bare) {
		// "BNN: News", "XYZ: News": what follows two codes says nothing of
		// a channel, and the codes differ.
		return resembleAs(a, b, false)
	}
	sameScript, similar = resembleAs(a, b, true)
	if similar || (a.bare == nil && b.bare == nil) {
		return sameScript, similar
	}
	if a.bare != nil {
		a = *a.bare
	}
	if b.bare != nil {
		b = *b.bare
	}
	bareScript, similar := resembleAs(a, b, true)
	return sameScript || bareScript, similar
}

// onlyGeneric reports a name with words, none of them distinctive.
func onlyGeneric(p parsedName) bool { return len(p.words) > 0 && !hasDistinctive(p) }

// resembleAs is resemble for one reading of the names; byCore says whether
// the same core, or one extending the other, is resemblance.
func resembleAs(a, b parsedName, byCore bool) (sameScript, similar bool) {
	if byCore && a.core != "" && a.core == b.core {
		// The same name, its words weak or not: "Channel 7", "TV One".
		return true, true
	}
	if byCore && (extends(a, b) || extends(b, a)) {
		return true, true
	}
	if len(a.words) == 0 && len(b.words) == 0 && sameRaw(a, b) {
		// "Channel 4", "4", "Channel Four".
		return true, true
	}
	if len(a.words) == 0 || len(b.words) == 0 || a.scripts&b.scripts == 0 {
		return false, false
	}
	if len(a.numbers) > 0 && len(b.numbers) > 0 && !slices.ContainsFunc(a.numbers, func(n string) bool { return slices.Contains(b.numbers, n) }) {
		// "Gamma 1" and "Gamma 2" are two channels.
		return true, false
	}
	overlap, distinctive := 0, false
	for _, w := range a.words {
		if slices.Contains(b.words, w) {
			overlap++
			distinctive = distinctive || !guideGenericWords[w]
		}
	}
	if distinctive && (2*overlap > max(len(a.words), len(b.words)) || overlap == min(len(a.words), len(b.words))) {
		return true, true
	}
	if distinctive && regionalFeeds(a, b) {
		return true, true
	}
	return true, spelledAlike(a, b)
}

// spelledAlike compares two names' letters rather than their words: the
// same run together ("Toon Town", "ToonTown"), initials ("BNN", "Beta News
// Network"), or, in scripts written without spaces, one holding more than
// half of the other.
func spelledAlike(a, b parsedName) bool {
	if sameSpelling(a.words, b.words) && (hasDistinctive(a) || hasDistinctive(b)) {
		return true
	}
	if initialsOf(a, b) || initialsOf(b, a) {
		return true
	}
	if !onlyUnspaced(a) || !onlyUnspaced(b) {
		return false
	}
	short, long := strings.Join(a.words, ""), strings.Join(b.words, "")
	if utf8.RuneCountInString(short) > utf8.RuneCountInString(long) {
		short, long = long, short
	}
	n := utf8.RuneCountInString(short)
	return n >= 2 && 2*n > utf8.RuneCountInString(long) && strings.Contains(long, short)
}

// sameSpelling compares the words run together without building either
// string. Word boundaries need not line up ("Toon Town", "ToonTown").
func sameSpelling(a, b []string) bool {
	var x, y string
	for {
		if x == "" && len(a) > 0 {
			x, a = a[0], a[1:]
		}
		if y == "" && len(b) > 0 {
			y, b = b[0], b[1:]
		}
		if x == "" || y == "" {
			return x == y
		}
		n := min(len(x), len(y))
		if x[:n] != y[:n] {
			return false
		}
		x, y = x[n:], y[n:]
	}
}

// extends reports a name whose core is a shorter name's core with words
// after it: the same channel's regional feed ("Channel 7", "Channel 7
// Capital"; "Zed Channel", "Zed Channel East"). The shorter name must say
// something on its own, a number or a distinctive word: "News" is not
// "News Extra".
func extends(short, long parsedName) bool {
	n := len(short.coreTokens)
	return n > 0 && n < len(long.coreTokens) && slices.Equal(short.coreTokens, long.coreTokens[:n]) &&
		(len(short.numbers) > 0 || hasDistinctive(short))
}

func hasDistinctive(p parsedName) bool {
	return slices.ContainsFunc(p.words, func(w string) bool { return !guideGenericWords[w] })
}

// singular is a generic word's plural read as the word ("movies",
// "movie"); every other word is itself.
func singular(w string) string {
	if one, ok := strings.CutSuffix(w, "s"); ok && guideGenericWords[one] {
		return one
	}
	return w
}

// initialsOf reports whether short is one Latin word of two to five letters
// that spells the initials of long's raw tokens ("bnn", "beta news
// network"), or such a word followed by long's last words ("gaf family",
// "great alpine family"), where long may have a short code before them
// ("xx great alpine family").
func initialsOf(short, long parsedName) bool {
	if len(short.raw) == 0 || len(short.raw) > len(long.raw) {
		return false
	}
	w, rest := short.raw[0], short.raw[1:]
	n := len(w)
	if n < 2 || n > 5 || (len(rest) == 0 && len(short.words) != 1) {
		return false
	}
	lead := len(long.raw) - n
	if lead < 0 || (lead > 0 && (len(rest) == 0 || lead > 1 || len(long.raw[0]) > 3 || !isASCIILetters(long.raw[0]))) {
		return false
	}
	if !slices.Equal(rest, long.raw[len(long.raw)-len(rest):]) {
		return false
	}
	for i, t := range long.raw[lead:] {
		if t[0] != w[i] {
			return false
		}
	}
	return isASCIILetters(w)
}

// sameRaw reports whether a name with no words is the same as another:
// the same numbers ("Channel 4", "Channel Four"), or the same raw tokens.
func sameRaw(a, b parsedName) bool {
	if len(b.words) > 0 || !sameSet(a.numbers, b.numbers) {
		return false
	}
	return len(a.numbers) > 0 || (len(a.raw) > 0 && sameSet(a.raw, b.raw))
}

// sameSet reports two short lists with the same members, however ordered or
// repeated, without sorting copies of them.
func sameSet(a, b []string) bool {
	within := func(x, y []string) bool {
		return !slices.ContainsFunc(x, func(w string) bool { return !slices.Contains(y, w) })
	}
	return within(a, b) && within(b, a)
}

func sorted(s []string) []string {
	out := slices.Clone(s)
	slices.Sort(out)
	return slices.Compact(out)
}

// guideOffers is what a guide channel offers to compare with: its display
// names; when none of them has a word, its key read as a name (the label
// before its first dot, "ToonTown" of "ToonTown.us"), unless the key is the
// digest a long id was bounded to (BoundKey).
//
// stray marks the offers that are a stray declaration's name (declarations).
func guideOffers(g GuideChannel, d declarations) (out []parsedName, stray []bool) {
	out = make([]parsedName, 0, len(g.DisplayNames))
	stray = make([]bool, 0, len(g.DisplayNames))
	words := false
	for _, name := range g.DisplayNames {
		p := parseName(name)
		if len(p.words) > 0 || len(p.numbers) > 0 || len(p.raw) > 0 {
			out = append(out, p)
			stray = append(stray, d.strays[name])
			words = words || len(p.words) > 0
		}
	}
	if words {
		return out, stray
	}
	if i := strings.LastIndex(g.Key, "sha256:"); i >= 0 && len(g.Key)-i-len("sha256:") == 64 {
		return out, stray
	}
	label := g.Key
	if i := strings.IndexByte(label, '.'); i > 0 {
		label = label[:i]
	}
	if p := parseName(label); len(p.words) > 0 {
		out, stray = append(out, p), append(stray, false)
	}
	return out, stray
}

// judgement is how a channel's name compares with what its guide channel
// offers: it resembles an offer that is not a stray's; it resembles only
// strays'; it was compared with something at all.
type judgement struct{ resembles, strayOnly, judged bool }

func judge(p parsedName, offered []parsedName, stray []bool) judgement {
	var j judgement
	for k, o := range offered {
		var similar bool
		if len(p.words) == 0 {
			// No words: the same name, the same numbers or raw tokens as an
			// offered name, or nothing.
			j.judged = true
			similar = (p.core != "" && p.core == o.core) || sameRaw(p, o)
		} else if len(o.words) == 0 {
			// A guide name of numbers alone ("4") is something to judge by,
			// and a name with words is not it.
			j.judged = true
			continue
		} else {
			var c bool
			c, similar = resemble(p, o)
			j.judged = j.judged || c
		}
		if similar && !stray[k] {
			j.resembles, j.strayOnly = true, false
			return j
		}
		j.strayOnly = j.strayOnly || similar
	}
	return j
}

// keepShared answers which of the channels (by index) sharing a guide
// channel keep it.
//
// On the id of a guide channel declared more than once, a channel that
// resembles only stray declarations' names is the strays' own, stamped with
// the family's id: it loses it.
func keepShared(names []string, g GuideChannel, d declarations) ([]bool, []parsedName) {
	keep := make([]bool, len(names))
	offered, stray := guideOffers(g, d)
	// Channels that could not be judged against the guide channel, by their
	// words, with what each was read as.
	unjudged := map[string][]int{}
	parsed := make([]parsedName, len(names))
	for i, name := range names {
		p := parseName(name)
		parsed[i] = p
		j := judge(p, offered, stray)
		keep[i] = j.resembles
		if len(p.words) > 0 && !j.judged {
			key := strings.Join(sorted(p.words), " ")
			unjudged[key] = append(unjudged[key], i)
		}
	}
	// The largest group of two or more copies keeps it, when it is the only
	// one that large. Channels with the same words are copies only if their
	// numbers agree ("Valley Sports", "Valley Sports 2"); "Gamma 1" and
	// "Gamma 2" are two channels, and such a group is no copies at all.
	var largest []int
	tie := false
	for _, members := range unjudged {
		if !numbersAgree(parsed, members) {
			continue
		}
		switch {
		case len(members) > len(largest):
			largest, tie = members, false
		case len(members) == len(largest):
			tie = true
		}
	}
	if len(largest) >= 2 && !tie {
		for _, i := range largest {
			keep[i] = true
		}
	}
	return keep, parsed
}

// maxCopyNames is how many names that differ in words or numbers, or
// distinct sets of numbers, copies of one channel may have. One channel's copies have a
// handful; past the bound the channels are read as not copies, which fails
// closed and keeps the pairwise comparisons bounded however many channels
// share an id.
const maxCopyNames = 32

// numbersAgree reports whether every two of the channels that carry numbers
// share one, as resemble reads them.
func numbersAgree(parsed []parsedName, members []int) bool {
	// Each distinct set of numbers once: thousands of copies of one
	// channel cost one comparison.
	var numbered [][]string
	seen := map[string]bool{}
	for _, i := range members {
		if len(parsed[i].numbers) == 0 {
			continue
		}
		key := strings.Join(sorted(parsed[i].numbers), " ")
		if !seen[key] {
			if len(numbered) == maxCopyNames {
				return false
			}
			seen[key] = true
			numbered = append(numbered, parsed[i].numbers)
		}
	}
	for x, a := range numbered {
		for _, b := range numbered[x+1:] {
			if !slices.ContainsFunc(a, func(n string) bool { return slices.Contains(b, n) }) {
				return false
			}
		}
	}
	return true
}

// declarations is what a guide channel's declarations say of it. A guide
// that declared an id again and again, each declaration naming another
// channel, is stamping it onto unrelated channels, as a playlist does:
// the guide channel is ambiguous. The names of one declaration (a call
// sign, a number, a brand, the name in two languages) are one channel's
// aliases and never make it ambiguous. With several declarations, it is
// ambiguous unless one declaration's name, an anchor, resembles more than
// half of them all, itself counted: the declarations of one channel's
// feeds ("Channel 7 HD", "Channel 7 SD", "Channel 7 Capital SD") have
// such a name; those of unrelated channels do not. Declarations past those
// whose names are kept count as unlike the rest, so the bound never lets a
// stamp through.
//
// The declarations an anchor resembles are the channel's family; the
// others are strays, the guide's stamp on a channel's own id ("Zed
// Channel" four times, "Pokerzone" and "Tots Jr" once each). A family of
// exactly half the declarations, two or more, is one too when the others
// resemble nothing, not even one another (halfFamily).
//
// Only names the guide channel offers (its display names) are marked: a
// channel resembling a stray's name and a family name not among them loses
// the id, and one resembling a family name not among them was never kept.
type declarations struct {
	ambiguous, several bool
	// strays are the strays' names, as declared.
	strays map[string]bool
}

func readDeclarations(g GuideChannel) declarations {
	if g.Declarations < 2 {
		return declarations{}
	}
	n := len(g.Declared)
	names := make([]parsedName, n)
	for i, name := range g.Declared {
		names[i] = parseName(name)
	}
	alike := make([]bool, n*n)
	reach := make([]int, n)
	for i := range n {
		alike[i*n+i] = true
		reach[i]++
		for j := i + 1; j < n; j++ {
			if _, similar := resemble(names[i], names[j]); similar {
				alike[i*n+j], alike[j*n+i] = true, true
				reach[i]++
				reach[j]++
			}
		}
	}
	inFamily := make([]bool, n)
	anchored := false
	for i := range n {
		if 2*reach[i] <= g.Declarations {
			continue
		}
		anchored = true
		for j := range n {
			inFamily[j] = inFamily[j] || alike[i*n+j]
		}
	}
	if !anchored && sameEventFeeds(g) {
		return declarations{several: true}
	}
	if !anchored && !halfFamily(reach, alike, inFamily, g.Declarations) {
		return declarations{ambiguous: true, several: true}
	}
	d := declarations{several: true}
	for i, name := range g.Declared {
		if !inFamily[i] {
			if d.strays == nil {
				d.strays = map[string]bool{}
			}
			d.strays[name] = true
		}
	}
	return d
}

// halfFamily marks in inFamily a family of exactly half the declarations,
// two or more, when every other declaration resembles no other: one
// channel's declarations among strays that share nothing. Every
// declaration must have been kept, and two lone declarations are no
// family.
func halfFamily(reach []int, alike, inFamily []bool, declarations int) bool {
	n := len(reach)
	if n != declarations {
		return false
	}
	anchor := slices.IndexFunc(reach, func(r int) bool { return r >= 2 && 2*r == declarations })
	if anchor < 0 {
		return false
	}
	for j := range n {
		if !alike[anchor*n+j] && reach[j] != 1 {
			return false
		}
	}
	for j := range n {
		inFamily[j] = alike[anchor*n+j]
	}
	return true
}

// sameEventFeeds reports declarations that are numbered feeds of one event:
// each written "label: event", the labels the same but for numbers and
// tags ("LGA 01", "LGA SD 01", "LGA 02"), and the event the same name with
// two distinctive words or more ("Reds vs. Blues"). Feeds of one channel
// told apart by numbers alone are two channels ("Gamma 1", "Gamma 2"); a
// guide that names one event on each is holding them together. Every
// declaration must have been kept.
func sameEventFeeds(g GuideChannel) bool {
	if len(g.Declared) < 2 || len(g.Declared) != g.Declarations {
		return false
	}
	var label, event parsedName
	for i, name := range g.Declared {
		before, after, found := strings.Cut(name, ":")
		if !found {
			return false
		}
		l, e := parseName(before), parseName(after)
		if i == 0 {
			label, event = l, e
			distinctive := 0
			for _, w := range e.words {
				if !guideGenericWords[w] {
					distinctive++
				}
			}
			if len(l.words) == 0 || distinctive < 2 {
				return false
			}
			continue
		}
		if !slices.Equal(l.words, label.words) || e.core != event.core {
			return false
		}
	}
	return true
}

// keepAmbiguous answers which channels (by index) keep the id of an
// ambiguous guide channel: none, but the largest group of two or more
// copies of one channel, when no other group is as large and each of its
// channels resembles more than half of the guide channel's declarations.
// Each member is judged, so the answer does not depend on their order.
func keepAmbiguous(names []string, g GuideChannel) []bool {
	keep := make([]bool, len(names))
	parsed := make([]parsedName, len(names))
	copies := map[string][]int{}
	for i, name := range names {
		parsed[i] = parseName(name)
		if key := copyKey(parsed[i]); key != "" {
			copies[key] = append(copies[key], i)
		}
	}
	var largest []int
	tie := false
	for _, members := range copies {
		if !numbersAgree(parsed, members) {
			continue
		}
		switch {
		case len(members) > len(largest):
			largest, tie = members, false
		case len(members) == len(largest):
			tie = true
		}
	}
	if len(largest) < 2 || tie {
		return keep
	}
	declared := make([]parsedName, len(g.Declared))
	for i, name := range g.Declared {
		declared[i] = parseName(name)
	}
	for _, i := range largest {
		resembled := 0
		for _, d := range declared {
			if _, similar := resemble(parsed[i], d); similar {
				resembled++
			}
		}
		if 2*resembled <= g.Declarations {
			return keep
		}
	}
	for _, i := range largest {
		keep[i] = true
	}
	return keep
}

// keepCopies narrows what keepShared kept to copies of one channel: two
// or more channels that keep one id must resemble one of them (a star), or
// none keeps it. A guide may list unrelated channels' names in one
// declaration of the id, as a station's aliases are listed; the playlist
// channels that share the id then each resemble one alias, and are not one
// channel. More than maxCopyNames differently worded names are not one
// channel's copies either.
func keepCopies(keep []bool, parsed []parsedName) []bool {
	// Each distinct name once, with how many channels have it: copies of
	// one channel are most often one name, and cost no comparison.
	var kept, weights []int
	index := map[readingKey]int{}
	total := 0
	for i, k := range keep {
		if !k {
			continue
		}
		total++
		key := readingKeyOf(parsed[i])
		if at, seen := index[key]; seen {
			weights[at]++
			continue
		}
		if len(kept) == maxCopyNames {
			return make([]bool, len(keep))
		}
		index[key] = len(kept)
		kept, weights = append(kept, i), append(weights, 1)
	}
	if len(kept) < 2 || 2*reachOrUnknown(parsed, kept, weights) > total {
		return keep
	}
	return make([]bool, len(keep))
}

// reachOrUnknown is how many channels the name (of those kept, by index
// into parsed, each weighted by its channels) that resembles the most of
// them resembles, itself included: a star, not a chain. Two names that
// cannot be compared (no script in common: "星光电影", "Starlight Cinema")
// count as alike: no evidence that they are two channels. resemble is the
// same both ways, so each pair is compared once.
func reachOrUnknown(parsed []parsedName, kept, weights []int) int {
	reach := slices.Clone(weights)
	for x := range kept {
		for y := x + 1; y < len(kept); y++ {
			if sameScript, similar := resemble(parsed[kept[x]], parsed[kept[y]]); similar || !sameScript {
				reach[x] += weights[y]
				reach[y] += weights[x]
			}
		}
	}
	return slices.Max(reach)
}

// readingKey is what resemble reads of a name: its core (its tokens in
// order, filler and numbers included), its code before a colon, its words
// and its numbers. Names alike in all of them resemble the same names.
type readingKey struct{ core, code, words, numbers string }

func readingKeyOf(p parsedName) readingKey {
	k := readingKey{core: p.core, code: p.code, words: copyKey(p)}
	switch len(p.numbers) {
	case 0:
	case 1:
		k.numbers = p.numbers[0]
	default:
		k.numbers = strings.Join(sorted(p.numbers), " ")
	}
	return k
}

// copyKey is what copies of one channel share: their words, or, for a name
// with none, the name itself ("Channel 7 HD" and "Channel 7 SD").
func copyKey(p parsedName) string {
	if len(p.words) > 0 {
		return strings.Join(sorted(p.words), " ")
	}
	return p.core
}

// regionalFeeds reports two names whose words differ only by regional
// words ("Televisa City", "Televisa West").
func regionalFeeds(a, b parsedName) bool {
	differ := func(x, y parsedName) bool {
		for _, w := range x.words {
			if !slices.Contains(y.words, w) && !guideRegionalWords[w] {
				return true
			}
		}
		return false
	}
	return !differ(a, b) && !differ(b, a)
}

func isASCIILetters(w string) bool {
	return w != "" && strings.IndexFunc(w, func(r rune) bool { return r > unicode.MaxASCII || !unicode.IsLetter(r) }) < 0
}
