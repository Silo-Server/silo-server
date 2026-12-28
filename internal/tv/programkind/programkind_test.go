package programkind

import (
	"fmt"
	"testing"
	"time"
)

func TestOfTextReadsWholeWordsInOrder(t *testing.T) {
	for text, want := range map[string]Kind{
		"Películas": Movie, "TV Shows": Series, "Deportes": Sports, "Children's": Kids, "Documentaries": Documentary, "Music": Music,
		"uk: SPORTS (backup)": Sports, "Kids Movies": Kids, "Sports News": Sports, "Movies & Series": Movie, "Animated Movie": Movie, "Animation": "",
		// A word inside another says nothing.
		"Showtime": "", "Newsome": "", "Sportsman": "", "Drama": "", "24/7": "",
	} {
		if got := OfText(text); got != want {
			t.Errorf("OfText(%q) = %q, want %q", text, got, want)
		}
	}
}

func TestResolveWeighsWhatIsStatedBeforeWhatIsInferred(t *testing.T) {
	for _, c := range []struct {
		name     string
		facts    Facts
		want     Kind
		inferred bool
	}{
		{"an administrator's choice over everything", Facts{Chosen: Kids, Scheduled: true, Categories: []string{"News"}}, Kids, false},
		{"an administrator's choice of none", Facts{Chosen: None, Categories: []string{"News"}, Numbered: true}, "", false},
		{"a category where nothing is inferred", Facts{StatedOnly: true, Categories: []string{"News"}}, News, false},
		{"a number where nothing is inferred", Facts{StatedOnly: true, Numbered: true, Inferred: News, Group: "Sports"}, "", false},
		{"text and group where nothing is inferred", Facts{StatedOnly: true, Inferred: Movie, Group: "Sports"}, "", false},
		{"a scheduled film, whatever its genres", Facts{Scheduled: true, Categories: []string{"Animation"}}, Movie, false},
		{"a scheduled episode", Facts{Scheduled: true, Numbered: true, Categories: []string{"News"}}, Series, false},
		{"a category over everything else", Facts{Categories: []string{"News"}, Numbered: true, Inferred: Movie, Group: "Sports"}, News, false},
		{"a program the guide says is for children", Facts{Categories: []string{"Children's"}, Numbered: true}, Kids, false},
		{"a numbered show on a kids channel", Facts{Numbered: true, Group: "US | Kids"}, Series, true},
		{"a film on a kids channel", Facts{Inferred: Movie, Group: "US | Kids"}, Movie, true},
		{"anything else on a kids channel", Facts{Group: "US | Kids", Channel: "Example Kids"}, "", false},
		{"a numbered show on a channel named for sports", Facts{Numbered: true, Group: "4K", Channel: "Example Sports 1"}, Sports, true},
		{"news on a sports channel", Facts{Inferred: News, Group: "Sports"}, Sports, true},
		{"a numbered news program", Facts{Numbered: true, Inferred: News, Group: "Entertainment"}, News, true},
		{"a numbered show on a news channel", Facts{Numbered: true, Group: "News"}, Series, true},
		{"a number over an inferred film", Facts{Numbered: true, Inferred: Movie}, Series, true},
		{"a film inferred on a news channel", Facts{Inferred: Movie, Group: "News"}, News, true},
		{"a film in a group that says nothing", Facts{Inferred: Movie, Group: "US | Entertainment"}, Movie, true},
		{"a category the table does not know", Facts{Categories: []string{"Drama"}, Group: "Movies"}, Movie, true},
		{"nothing known", Facts{Group: "US | Entertainment", Channel: "Example One"}, "", false},
	} {
		if got, inferred := Resolve(c.facts); got != c.want || inferred != c.inferred {
			t.Errorf("%s: %q, inferred %v; want %q, %v", c.name, got, inferred, c.want, c.inferred)
		}
	}
}

const plot = "A lighthouse keeper finds a letter that was never sent and sets out to deliver it."

// film is a program shown the way a channel shows a film.
func film(title string) Program {
	return Program{Title: title, Description: plot + " " + title, Length: 100 * time.Minute}
}

func last(schedule ...Program) Kind { return Infer(schedule)[len(schedule)-1] }

func TestInferReadsAProgramsOwnText(t *testing.T) {
	cast := film("The Unsent Letter")
	cast.Description = "A lighthouse keeper (Ann Example) finds a letter (Bo Sample, Cy Placeholder)."
	part := cast
	part.Description = "The keeper finds a letter (Part One) and reads it to the whole village (Season Finale)."
	guest := cast
	guest.Description = "The week's stories from the coast, with a harbor pilot (Ann Example) in the studio all morning."
	match := cast
	match.Title = "Championship Boxing"
	short := cast
	short.Length = 60 * time.Minute
	live := cast
	live.Fresh = true
	dated := film("The Unsent Letter")
	dated.Description = "Drama · 1974 · PG — " + plot
	about := Program{Title: "Harbor Songs", Length: time.Hour, Description: plot + " On the way he remembers the music videos of his youth and the friends he made them with, one by one."}
	for _, c := range []struct {
		name    string
		program Program
		want    Kind
	}{
		{"a film's cast after its roles", cast, Movie},
		{"parentheses that name no one", part, ""},
		{"one guest named", guest, ""},
		{"a sport that names its athletes", match, ""},
		{"a cast in an hour's slot", short, ""},
		{"a cast in a live broadcast", live, ""},
		{"a film's genre and year", dated, Movie},
		{"a show about music videos", about, ""},
		{"a fixture", Program{Title: "College Basketball : North at South", Length: 2 * time.Hour}, Sports},
		{"a sport with no fixture", Program{Title: "Basketball Stories : Growing Up", Length: time.Hour}, ""},
		{"a newscast", Program{Title: "Evening News at 6", Length: time.Hour}, News},
		{"music videos", Program{Title: "Night Mix", Description: "The latest music videos.", Length: time.Hour}, Music},
		{"an advert", Program{Title: "Paid Programming", Length: 30 * time.Minute}, Shopping},
	} {
		if got := last(c.program); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestInferTakesLongOneOffsForFilmsOnlyOnAChannelOfFilms(t *testing.T) {
	var films []Program
	for i := range 6 {
		films = append(films, film(fmt.Sprintf("Film %c", 'A'+i)))
	}
	if got := last(append(films, film("Bad News Band"))...); got != Movie {
		t.Errorf("a film on a channel of films: %q", got)
	}
	if got := last(films[0], films[1]); got != "" {
		t.Errorf("one of two long programs: %q", got)
	}
	// Half the airtime is a series: the channel shows anything.
	mixed := append([]Program{}, films...)
	for i := range 10 {
		mixed = append(mixed, Program{Title: "Harbor", Description: fmt.Sprint(plot, i), Length: time.Hour, Numbered: true})
	}
	if got := last(append(mixed, film("The Unsent Letter"))...); got != "" {
		t.Errorf("a long program on a mixed channel: %q", got)
	}
	// Long one-off programs fill a sports channel no less.
	var fixtures []Program
	for _, title := range []string{"Cup 26/27: North vs South", "Cup 26/27: East vs West", "Cup 26/27: North vs East", "Example Marathon 2026", "Rowing Finals 2026", "Harbor Regatta 2026"} {
		fixtures = append(fixtures, film(title))
	}
	if got := last(fixtures...); got != "" {
		t.Errorf("an event on a channel of events: %q", got)
	}
	// So do a talk channel's shows, at the same hour every day.
	var talk []Program
	monday := time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC)
	for day := range 3 {
		for i := range 4 {
			show := film(fmt.Sprintf("Talk %c", 'A'+i))
			show.Start = monday.AddDate(0, 0, day).Add(time.Duration(2*i) * time.Hour)
			talk = append(talk, show)
		}
	}
	if got := last(talk...); got != "" {
		t.Errorf("a daily talk show: %q", got)
	}
	// Naming its guests makes it no film either.
	for i := range talk {
		talk[i].Description = "A pilot (Ann Example) and a cook (Bo Sample) sit down with the hosts."
	}
	if got := last(talk...); got != "" {
		t.Errorf("a daily talk show that names its guests: %q", got)
	}
	// An advert between films is on all day.
	advert := append([]Program{}, films...)
	for range filmAirings + 1 {
		advert = append(advert, film("A Better Mattress"))
	}
	if got := last(advert...); got != "" {
		t.Errorf("a program on all day: %q", got)
	}
}

func TestInferCarriesAShowsNumberToItsOtherAirings(t *testing.T) {
	numbered := Program{Title: "Harbor", Description: plot, Length: time.Hour, Numbered: true}
	if got := last(numbered, Program{Title: "Harbor : Holiday Special", Length: time.Hour}); got != Series {
		t.Errorf("another airing as long: %q", got)
	}
	if got := last(numbered, film("Harbor")); got != "" {
		t.Errorf("a film of the same title: %q", got)
	}
}

func TestInferReadsARadioChannelsSongs(t *testing.T) {
	var songs []Program
	for i := range enoughSongs {
		songs = append(songs, Program{Title: fmt.Sprintf("The Examples – Song %d", i), Length: 4 * time.Minute})
	}
	if got := last(songs...); got != Music {
		t.Errorf("a song on a radio channel: %q", got)
	}
	if got := last(songs[0]); got != "" {
		t.Errorf("a short program with a dash: %q", got)
	}
}

func TestCutTitleEpisodeReadsOnlyATrailingNumber(t *testing.T) {
	if season, episode, rest, ok := CutTitleEpisode("Flights - Part 2 - S01E11"); !ok || season != 1 || episode != 11 || rest != "Flights - Part 2" {
		t.Errorf("got %d, %d, %q, %v", season, episode, rest, ok)
	}
	for _, title := range []string{"Harbor - S01E11 Repeat", "Harbor - Storm", "S01E11"} {
		if _, _, rest, ok := CutTitleEpisode(title); ok || rest != title {
			t.Errorf("CutTitleEpisode(%q) = %q, %v", title, rest, ok)
		}
	}
}

func TestCutEpisodeReadsOnlyALeadingNumber(t *testing.T) {
	for _, c := range []struct {
		in              string
		season, episode int
		rest            string
		ok              bool
	}{
		{"S04 E06 In the harbor, a storm.", 4, 6, "In the harbor, a storm.", true},
		{"S2026E12The Letter", 2026, 12, "The Letter", true},
		{"S1 E33", 1, 33, "", true},
		{"S2026 In review.", 0, 0, "S2026 In review.", false},
		{"See S04 E06.", 0, 0, "See S04 E06.", false},
		{"SOS Ember", 0, 0, "SOS Ember", false},
		{"S04 E123456 x", 0, 0, "S04 E123456 x", false},
	} {
		season, episode, rest, ok := CutEpisode(c.in)
		if season != c.season || episode != c.episode || rest != c.rest || ok != c.ok {
			t.Errorf("CutEpisode(%q) = %d, %d, %q, %v", c.in, season, episode, rest, ok)
		}
	}
}
