package programkind

import (
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Program is what a guide says of one program that Infer reads.
type Program struct {
	Title, Description string
	Start              time.Time
	Length             time.Duration
	// Numbered is a program with a season or an episode number.
	Numbered bool
	// Fresh is one the guide marks as live or new: no film.
	Fresh bool
}

const (
	// A film's slot is this long. The upper bound leaves out channels that
	// list a whole day as one program.
	filmMin = 75 * time.Minute
	filmMax = 270 * time.Minute
	// A film is described in one way, or two (a guide in two languages),
	// and is not on all day long: an advert or a block of clips is.
	filmDescriptions = 2
	filmAirings      = 6
	// A film's description is a sentence, not a label.
	filmDescription = 40
	// stockDescription is the longest a block of clips is described in.
	stockDescription = 150
	// movieChannel is the share of its airtime that films fill on a
	// channel of films, and enoughFilms how many it lists: one or two long
	// programs say nothing of a channel.
	movieChannel = 0.6
	enoughFilms  = 5
	// A radio channel lists its songs ("Artist – Song"), each this long at
	// most; radioChannel is the share of its programs that are.
	songMax      = 15 * time.Minute
	radioChannel = 0.6
	enoughSongs  = 20
)

// title is what a channel's schedule shows of one title.
type title struct {
	airings int
	// descriptions are the first filmDescriptions+1 different ones.
	descriptions []string
	// numbered are the lengths of its numbered airings.
	numbered []time.Duration
	// starts are the first starts, and daily that two of them are at the
	// same time on different days: a talk show, not a film.
	starts []time.Time
	daily  bool
}

// sameTime is how far apart two starts of a daily program can be.
const sameTime = 15 * time.Minute

func (t *title) air(start time.Time) {
	for _, other := range t.starts {
		apart := start.Sub(other).Abs()
		days := apart.Round(24 * time.Hour)
		t.daily = t.daily || days > 0 && (apart-days).Abs() <= sameTime
	}
	if len(t.starts) < filmAirings {
		t.starts = append(t.starts, start)
	}
}

// Infer says what each of a guide channel's programs is, "" where its texts
// and times do not tell. It reads nothing but the channel's own schedule, so
// a guide of any number of channels costs one pass over its programs.
//
// The rules were measured on two guides without categories, of 40,000 and
// 300,000 programs (docs/architecture/tv-live-contract.md, "What a program is"). A change to
// one needs the same check: read a sample of what it labels.
func Infer(programs []Program) []Kind {
	titles := titlesOf(programs)
	out := make([]Kind, len(programs))
	// films are the programs that look like films, and count and filmed how
	// many the channel has and the airtime they fill.
	films := make([]bool, len(programs))
	var all, filmed time.Duration
	count := 0
	for i, p := range programs {
		all += p.Length
		t := titles[show(p.Title)]
		says, film := stated(p), filmLength(p)
		switch {
		case says == Sports, p.Numbered:
			out[i] = says
		case film && !event(p.Title) && (dated(p.Description) || namesCast(p.Description) && !sporting(p.Title) && !t.daily):
			out[i], films[i] = Movie, true
		default:
			films[i] = film && oneOff(p, t)
			out[i] = says
			if says == "" && t.airsNumbered(p.Length) {
				out[i] = Series
			}
		}
		if films[i] && (out[i] == "" || out[i] == Movie) {
			filmed += p.Length
			count++
		}
	}
	nameSongs(programs, out)
	if count < enoughFilms || float64(filmed) < movieChannel*float64(all) {
		return out
	}
	for i := range out {
		// "Bad News Bears" is a film on a channel of films.
		if films[i] && (out[i] == "" || out[i] == News) {
			out[i] = Movie
		}
	}
	return out
}

func titlesOf(programs []Program) map[string]*title {
	titles := make(map[string]*title)
	for _, p := range programs {
		name := show(p.Title)
		t := titles[name]
		if t == nil {
			t = &title{}
			titles[name] = t
		}
		t.airings++
		t.air(p.Start)
		if len(t.descriptions) <= filmDescriptions && !slices.Contains(t.descriptions, p.Description) {
			t.descriptions = append(t.descriptions, p.Description)
		}
		if p.Numbered {
			t.numbered = append(t.numbered, p.Length)
		}
	}
	for _, t := range titles {
		slices.Sort(t.numbered)
	}
	return titles
}

// nameSongs marks the songs of a radio channel as music.
func nameSongs(programs []Program, out []Kind) {
	songs := 0
	for _, p := range programs {
		if song(p) {
			songs++
		}
	}
	if songs < enoughSongs || float64(songs) < radioChannel*float64(len(programs)) {
		return
	}
	for i, p := range programs {
		if out[i] == "" && song(p) {
			out[i] = Music
		}
	}
}

// filmLength reports a program that can be a film by its length and marks.
func filmLength(p Program) bool {
	return !p.Numbered && !p.Fresh && p.Length >= filmMin && p.Length <= filmMax
}

// oneOff reports a program shown the way a channel shows a film.
func oneOff(p Program, t *title) bool {
	return len(t.numbered) == 0 && !t.daily && len(t.descriptions) <= filmDescriptions && t.airings <= filmAirings &&
		utf8.RuneCountInString(p.Description) >= filmDescription && p.Description != p.Title && show(p.Title) == p.Title &&
		!event(p.Title) && !sporting(p.Title)
}

// song reports a program that is one song on a radio channel.
func song(p Program) bool {
	return !p.Numbered && p.Length <= songMax && strings.Contains(p.Title, " – ")
}

// dated reports a description that opens with a film's genre and year, as
// some guides write it: "Crime · 1974 · R — ...".
func dated(description string) bool {
	genre, rest, ok := strings.Cut(description, " · ")
	if !ok || len(genre) > 30 {
		return false
	}
	year, after, ok := leadingNumber(rest, 4)
	return ok && year >= 1900 && year < 2100 && (after == "" || after[0] == ' ')
}

// event reports a title that names a fixture or an edition, as a sports
// channel's do: "Cup 26/27: Home vs Away", "Example Marathon 2026". It
// costs the few films so named their kind.
func event(title string) bool {
	for _, between := range []string{" vs ", " vs. ", " v ", " x ", " @ "} {
		if strings.Contains(title, between) {
			return true
		}
	}
	for _, word := range strings.FieldsFunc(title, func(r rune) bool { return r != '/' && !unicode.IsDigit(r) }) {
		if len(word) == 5 && word[2] == '/' || len(word) == 4 && strings.HasPrefix(word, "20") {
			return true
		}
	}
	return false
}

// airsNumbered reports that the title's other airings have episode numbers
// and are about as long: a film can share a series' title.
func (t *title) airsNumbered(length time.Duration) bool {
	if len(t.numbered) == 0 {
		return false
	}
	median := t.numbered[len(t.numbered)/2]
	return length >= median/2 && length <= median*3/2+5*time.Minute
}

// show is a title without the episode or event some guides put after it:
// "Example Show : Pilot".
func show(title string) string {
	name, _, _ := strings.Cut(title, " : ")
	return name
}

// stated is the kind a program's title, or a stock description, says.
func stated(p Program) Kind {
	name, pairing, _ := strings.Cut(p.Title, " : ")
	if pairing != "" && sporting(name) && versus(pairing) {
		return Sports
	}
	if !p.Numbered {
		title, description := strings.ToLower(p.Title), strings.ToLower(p.Description)
		switch {
		case strings.Contains(title, "paid program"), strings.Contains(description, "paid program"),
			strings.Contains(title, "infomercial"), title == "shopping":
			return Shopping
		case strings.Contains(title, "music videos"),
			// A longer text tells of a show about them.
			len(description) <= stockDescription && strings.Contains(description, "music videos"):
			return Music
		}
	}
	for _, word := range words(name) {
		switch word {
		case "news", "newscast", "noticias", "noticiero", "noticentro":
			return News
		}
	}
	return ""
}

func sporting(title string) bool {
	for _, word := range words(title) {
		if kindOfWord[word].kind == Sports || word == "volleyball" || word == "softball" || word == "lacrosse" || word == "bowl" {
			return true
		}
	}
	return false
}

// versus reports a pairing: "Home vs. Away", "Away at Home".
func versus(text string) bool {
	return strings.Contains(text, " vs ") || strings.Contains(text, " vs. ") || strings.Contains(text, " at ") || strings.Contains(text, " @ ")
}

// notNames are words in the parentheses of a description that names no one:
// "(Part One)", "(Season Finale)", "(In Stereo)".
var notNames = map[string]bool{"part": true, "season": true, "series": true, "episode": true, "finale": true, "premiere": true,
	"live": true, "repeat": true, "new": true, "stereo": true, "hd": true, "subtitles": true, "subtitled": true, "captioned": true}

// namesCast reports a description that names its actors after their roles,
// as film listings do: "A sailor (Ann Example) returns to a town (Bo
// Sample, Cy Placeholder)". It names two people or more: one alone can be
// a guest, an official or a place.
func namesCast(description string) bool {
	for named := 0; ; {
		_, rest, ok := strings.Cut(description, "(")
		if !ok {
			return false
		}
		inside, after, ok := strings.Cut(rest, ")")
		if !ok {
			return false
		}
		if people(inside) {
			if named += 1 + strings.Count(inside, ", "); named > 1 {
				return true
			}
		}
		description = after
	}
}

func people(list string) bool {
	for i, name := range strings.Split(list, ", ") {
		parts := strings.Split(name, " ")
		if i == 0 && (len(parts) < 2 || len(parts) > 4) {
			return false
		}
		if first, _ := utf8.DecodeRuneInString(name); !unicode.IsUpper(first) {
			return false
		}
		if i > 0 {
			continue
		}
		for _, part := range parts {
			first, _ := utf8.DecodeRuneInString(part)
			if !unicode.IsUpper(first) || strings.ContainsAny(part, ":;/!?0123456789") || notNames[strings.ToLower(part)] {
				return false
			}
		}
	}
	return true
}

// CutTitleEpisode reads the number some guides write at the end of a title
// ("The Letter - S01E11"), and answers the title without it.
func CutTitleEpisode(title string) (season, episode int, rest string, ok bool) {
	at := strings.LastIndex(title, " - S")
	if at <= 0 {
		return 0, 0, title, false
	}
	season, episode, after, ok := CutEpisode(title[at+3:])
	if !ok || after != "" {
		return 0, 0, title, false
	}
	return season, episode, strings.TrimRight(title[:at], " "), true
}

// CutEpisode reads the season and episode number some guides write at the
// start of a description ("S04 E06 The crew returns.") for want of a field,
// and answers the description without it.
func CutEpisode(description string) (season, episode int, rest string, ok bool) {
	rest, ok = strings.CutPrefix(description, "S")
	if !ok {
		return 0, 0, description, false
	}
	season, rest, ok = leadingNumber(rest, 4)
	if !ok {
		return 0, 0, description, false
	}
	rest, ok = strings.CutPrefix(strings.TrimPrefix(rest, " "), "E")
	if !ok {
		return 0, 0, description, false
	}
	episode, rest, ok = leadingNumber(rest, 5)
	if !ok {
		return 0, 0, description, false
	}
	return season, episode, strings.TrimLeft(rest, " -–:.|"), true
}

// leadingNumber cuts a number of at most digits digits off the front of s.
func leadingNumber(s string, digits int) (n int, rest string, ok bool) {
	end := 0
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	if end == 0 || end > digits {
		return 0, s, false
	}
	n, err := strconv.Atoi(s[:end])
	return n, s[end:], err == nil
}
