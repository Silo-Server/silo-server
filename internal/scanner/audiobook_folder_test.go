package scanner

import (
	"reflect"
	"testing"
)

// The cases follow Audiobookshelf 2.38: the examples in scandir.js
// getSequence, its documented Author/Series/Title layouts, and
// test/server/utils/parsers/parseNameString.test.js.
func TestParseAudiobookPath(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		relPath string
		want    audiobookPathMetadata
	}{
		{"Title", audiobookPathMetadata{Title: "Title"}},
		{"Author/Title", audiobookPathMetadata{Title: "Title", Authors: []string{"Author"}}},
		// A position is read only below a series folder.
		{"Author/1 - Title", audiobookPathMetadata{Title: "1 - Title", Authors: []string{"Author"}}},
		{"Genre/Author/Series/Title", audiobookPathMetadata{Title: "Title", Authors: []string{"Author"}, Series: "Series"}},
		{"Arthur Conan Doyle/Sherlock Holmes/1 - The Adventures of Sherlock Holmes", audiobookPathMetadata{
			Title: "The Adventures of Sherlock Holmes", Authors: []string{"Arthur Conan Doyle"}, Series: "Sherlock Holmes", SeriesSequence: "1"}},
		{"Ada Lab/Lab Saga/Lab Saga 2 - The Disc Book", audiobookPathMetadata{
			Title: "Lab Saga 2 - The Disc Book", Authors: []string{"Ada Lab"}, Series: "Lab Saga"}},
		// getSequence's own examples.
		{"A/S/Book 2 - Title - Subtitle", audiobookPathMetadata{Title: "Title - Subtitle", Authors: []string{"A"}, Series: "S", SeriesSequence: "2"}},
		{"A/S/Title - Subtitle - Vol 12", audiobookPathMetadata{Title: "Title - Subtitle", Authors: []string{"A"}, Series: "S", SeriesSequence: "12"}},
		{"A/S/Title - volume 9 - Subtitle", audiobookPathMetadata{Title: "Title - Subtitle", Authors: []string{"A"}, Series: "S", SeriesSequence: "9"}},
		{"A/S/Vol. 3 Title Here - Subtitle", audiobookPathMetadata{Title: "Title Here - Subtitle", Authors: []string{"A"}, Series: "S", SeriesSequence: "3"}},
		{"A/S/1980 - Book 2 - Title", audiobookPathMetadata{Title: "Title", Authors: []string{"A"}, Series: "S", SeriesSequence: "2", Year: 1980}},
		{"A/S/Volume 12. Title - Subtitle", audiobookPathMetadata{Title: "Title - Subtitle", Authors: []string{"A"}, Series: "S", SeriesSequence: "12"}},
		{"A/S/100 - Book Title", audiobookPathMetadata{Title: "Book Title", Authors: []string{"A"}, Series: "S", SeriesSequence: "100"}},
		{"A/S/6. Title", audiobookPathMetadata{Title: "Title", Authors: []string{"A"}, Series: "S", SeriesSequence: "6"}},
		{"A/S/0.5 - Book Title", audiobookPathMetadata{Title: "Book Title", Authors: []string{"A"}, Series: "S", SeriesSequence: "0.5"}},
		{"A/S/01 - Title", audiobookPathMetadata{Title: "Title", Authors: []string{"A"}, Series: "S", SeriesSequence: "1"}},
		{"A/S/101 Dalmatians", audiobookPathMetadata{Title: "101 Dalmatians", Authors: []string{"A"}, Series: "S"}},
		{"A/S/101. Dalmatians", audiobookPathMetadata{Title: "Dalmatians", Authors: []string{"A"}, Series: "S", SeriesSequence: "101"}},
		// Every piece at once, in the order Audiobookshelf strips them.
		{"Terry Goodkind/Sword of Truth/Vol 1 - 1994 - Wizards First Rule {Sam Tsoutsouvas} [B002V0QK4C]", audiobookPathMetadata{
			Title: "Wizards First Rule", Authors: []string{"Terry Goodkind"}, Narrators: []string{"Sam Tsoutsouvas"},
			Series: "Sword of Truth", SeriesSequence: "1", Year: 1994, ASIN: "B002V0QK4C"}},
		{"Author/(1995) - Title", audiobookPathMetadata{Title: "Title", Authors: []string{"Author"}, Year: 1995}},
		{"Author/Title (1995)", audiobookPathMetadata{Title: "Title (1995)", Authors: []string{"Author"}}},
		{"Steven Levy/Hackers - Heroes of the Computer Revolution {Mike Chamberlain}", audiobookPathMetadata{
			Title: "Hackers - Heroes of the Computer Revolution", Authors: []string{"Steven Levy"}, Narrators: []string{"Mike Chamberlain"}}},
		{"Title {Jane Doe & John Smith}", audiobookPathMetadata{Title: "Title", Narrators: []string{"Jane Doe", "John Smith"}}},
		{"Title {}", audiobookPathMetadata{Title: "Title"}},
		{"[B003ZWFO7E] The Way of Kings", audiobookPathMetadata{Title: "The Way of Kings", ASIN: "B003ZWFO7E"}},
		// An ASIN must stand alone and be upper case.
		{"The Way of Kings[B003ZWFO7E]", audiobookPathMetadata{Title: "The Way of Kings[B003ZWFO7E]"}},
		{"The Way of Kings [b003zwfo7e]", audiobookPathMetadata{Title: "The Way of Kings [b003zwfo7e]"}},
		{"Doyle, Arthur Conan/The Lost World", audiobookPathMetadata{Title: "The Lost World", Authors: []string{"Arthur Conan Doyle"}}},
		{"Terry Pratchett & Neil Gaiman/Good Omens", audiobookPathMetadata{Title: "Good Omens", Authors: []string{"Terry Pratchett", "Neil Gaiman"}}},
	} {
		if got := parseAudiobookPath(tc.relPath); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("parseAudiobookPath(%q) =\n %+v\nwant\n %+v", tc.relPath, got, tc.want)
		}
	}
}
