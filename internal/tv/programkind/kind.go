// Package programkind works out what a TV program is (a movie, an episode of
// a series, sports, ...) for the guide's colors and the type a client names.
//
// Many guides give no category at all, so there are two parts. Infer reads a
// guide channel's schedule when the guide is refreshed and says what its
// texts and times show; the answer is stored with the program. Resolve runs
// when a program is read and weighs that against what the guide states, the
// library item a scheduled channel plays and the group the channel is in,
// any of which can change without a refresh. Both leave a program without a
// kind when unsure: a wrong one is worse than none.
package programkind

import (
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// Kind is what a program is; "" when nothing says.
type Kind string

const (
	Kids        Kind = "kids"
	Sports      Kind = "sports"
	News        Kind = "news"
	Shopping    Kind = "shopping"
	Movie       Kind = "movie"
	Documentary Kind = "documentary"
	Music       Kind = "music"
	Series      Kind = "series"
)

// None is an administrator's choice that a channel's programs have no kind.
// Resolve never answers it.
const None Kind = "none"

// Choices are the kinds an administrator can set on a channel.
var Choices = []Kind{Movie, Series, Sports, News, Kids, Music, Documentary, Shopping, None}

// kidsWords are the words by which a guide says a program is for children.
// "Animation" and "cartoon" are not among them: many are for adults.
const kidsWords = "kid children childrens preschool infantil infantiles kinder enfant jeunesse bambini"

// kinds are the words that name a kind, as guides and playlist groups write
// them: in the singular (a trailing "s" is tried without) and without
// accents. Where a text names two kinds the first here wins: "Kids Movies"
// is kids, "Sports News" sports.
var kinds = []struct {
	kind  Kind
	words string
}{
	{Kids, kidsWords},
	{Sports, "sport esport eurosport supersport talksport football soccer futbol basketball baseball hockey tennis golf cricket rugby racing motorsport boxing wrestling " +
		"cycling athletics olympics deporte nfl nba mlb nhl ufc mma"},
	{News, "news newscast headline noticia nachrichten notizie actualite"},
	{Shopping, "shopping teleshopping infomercial"},
	{Movie, "movie film cinema cine kino pelicula filme"},
	{Documentary, "documentary documentaries docuseries documental documentaire dokumentation dokumentarfilm documentario"}, //nolint:misspell // French and other languages
	{Music, "music musica musik musique concert"},
	{Series, "series serie serien show episode sitcom soap telenovela novela entertainment reality"},
}

type ranked struct {
	kind Kind
	rank int
}

var kindOfWord = func() map[string]ranked {
	out := map[string]ranked{}
	for rank, k := range kinds {
		for word := range strings.FieldsSeq(k.words) {
			out[word] = ranked{k.kind, rank}
		}
	}
	return out
}()

// words are a text's words: lower case, accents off, everything that is not
// a letter or a digit a gap.
func words(text string) []string {
	return strings.FieldsFunc(strings.ToLower(strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		return r
	}, norm.NFKD.String(text))), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

// OfText is the kind that categories or a group's name say. Country and
// quality marks around the word ("US |", "HD", "(Backup)") say nothing and
// are passed over, as is any other word that names no kind.
func OfText(texts ...string) Kind { return ofText(texts, nil) }

// ofText is OfText that passes over the words without.
func ofText(texts []string, without map[string]bool) Kind {
	best := ranked{rank: len(kinds)}
	for _, text := range texts {
		for _, word := range words(text) {
			if without[word] || without[strings.TrimSuffix(word, "s")] {
				continue
			}
			named, ok := kindOfWord[word]
			if !ok {
				named, ok = kindOfWord[strings.TrimSuffix(word, "s")]
			}
			if ok && named.rank < best.rank {
				best = named
			}
		}
	}
	return best.kind
}

// Facts is what is known of a program when it is read.
type Facts struct {
	// Chosen is the kind an administrator set for every program on the
	// channel, "" for none set, and StatedOnly that nothing is inferred for
	// the channel's source.
	Chosen     Kind
	StatedOnly bool
	// Scheduled is a slot of a scheduled channel, which plays a library
	// file: an episode when Numbered, else a movie.
	Scheduled bool
	// Numbered is a program with a season or an episode number.
	Numbered   bool
	Categories []string
	// Inferred is what Infer said of it.
	Inferred Kind
	// Group and Channel are the names of the channel's group and of the
	// channel.
	Group, Channel string
}

// shoppingChannels are the names of shopping channels that do not say so.
var shoppingChannels = map[string]bool{"qvc": true, "hsn": true, "jtv": true, "jewelry": true}

// Resolve is the kind of a program and whether it was inferred, rather than
// set by an administrator or stated by the library or the guide's own
// category. Everything inferred goes when nothing is to be (StatedOnly).
//
// What an administrator chose for the channel stands over everything. Then a
// category wins. A sports channel, by its group or its own name,
// keeps that kind even for a numbered program. Elsewhere a title that says
// what the program is ("Evening News") comes before a number, and a number
// before anything else inferred. What the channel is has the last word.
//
// Kids is never inferred: it reads as a promise that a program is fit for
// children, which a channel cannot make (a kids channel shows adult cartoons
// at night). Only the guide's own category or an administrator says it.
func Resolve(f Facts) (kind Kind, inferred bool) {
	switch f.Chosen {
	case "":
	case None:
		return "", false
	default:
		return f.Chosen, false
	}
	if f.Scheduled {
		if f.Numbered {
			return Series, false
		}
		return Movie, false
	}
	if kind := OfText(f.Categories...); kind != "" {
		return kind, false
	}
	if f.StatedOnly {
		return "", false
	}
	channel := ofChannel(f.Group, f.Channel)
	if channel == Sports {
		return channel, true
	}
	switch f.Inferred {
	case Sports, News, Shopping:
		return f.Inferred, true
	}
	if f.Numbered {
		return Series, true
	}
	// A film is inferred from how a channel looks. A group or a name that
	// says it is another kind of channel knows better.
	if f.Inferred != "" && (f.Inferred != Movie || channel == "" || channel == Series) {
		return f.Inferred, true
	}
	return channel, channel != ""
}

// saysNothing are the words of a group that say nothing of a program on its
// channels: an "Entertainment" group holds movie channels too, and for a
// "Kids" one see Resolve.
var saysNothing = func() map[string]bool {
	out := map[string]bool{"entertainment": true}
	for word := range strings.FieldsSeq(kidsWords) {
		out[word] = true
	}
	return out
}()

// ofChannel is what a channel's group says it shows, else what its name
// does. A name says less than a group. A movie channel has short programs
// between its films, a news channel talk shows and a local station anything,
// and a channel that shows one series all day has its name; but sports and
// shopping channels show little else.
func ofChannel(group, name string) Kind {
	if kind := ofText([]string{group}, saysNothing); kind != "" {
		return kind
	}
	switch kind := OfText(name); kind {
	case Sports, Shopping:
		return kind
	}
	for _, word := range words(name) {
		if shoppingChannels[word] {
			return Shopping
		}
	}
	return ""
}
