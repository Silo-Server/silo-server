package scanner

import (
	"path/filepath"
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

func TestParseAudiobookPathNames(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"John Smith", []string{"John Smith"}},
		{"Smith, John", []string{"John Smith"}},
		{"John Smith & Jane Doe", []string{"John Smith", "Jane Doe"}},
		{"John Smith and Jane Doe", []string{"John Smith", "Jane Doe"}},
		{"John Smith, Jane Doe and John Doe", []string{"John Smith", "Jane Doe", "John Doe"}},
		{"John Smith; Jane Doe", []string{"John Smith", "Jane Doe"}},
		{"Smith, John, Doe, Jane", []string{"John Smith", "Jane Doe"}},
		{"John Smith, Jones, James Doe, Ludwig von Mises", []string{"John Smith", "Jones", "James Doe", "Ludwig von Mises"}},
		{"Jones; John Smith; James Doe; Ludwig von Mises", []string{"Jones", "John Smith", "James Doe", "Ludwig von Mises"}},
		{"Smith, John Jr.", []string{"John Jr. Smith"}},
		{"von Mises, Ludwig", []string{"Ludwig von Mises"}},
		{"张三, 李四", []string{"张三", "李四"}},
		{"John Smith & John Smith", []string{"John Smith"}},
		{"John Smith,", []string{"John Smith"}},
		// parseFullName drops titles, suffixes and nicknames, and recases a
		// name written all in one case.
		{"H. G. Wells", []string{"H. G. Wells"}},
		{"Sir Arthur Conan Doyle", []string{"Arthur Conan Doyle"}},
		{"Dr. Seuss", []string{"Seuss"}},
		{"Martin Luther King Jr.", []string{"Martin Luther King"}},
		{`John "Jack" Smith`, []string{"John Smith"}},
		{"JOHN O'NEIL", []string{"John O'Neil"}},
		{"ludwig von mises", []string{"Ludwig von Mises"}},
		{"Gabriel García Márquez", []string{"Gabriel García Márquez"}},
	} {
		if got := parseAudiobookPathNames(tc.in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("parseAudiobookPathNames(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// The path fills only what the tags leave empty; a loose file in a library
// root gives only its title.
func TestAudiobookFilesystemFallbacks(t *testing.T) {
	t.Parallel()
	root := filepath.Join(string(filepath.Separator), "library")
	nested := filepath.Join(root, "Fantasy")
	book := filepath.Join(root, "Wave Author", "Saga", "2 - The Book {Ned Reader}")
	parts := []string{filepath.Join(book, "01.mp3"), filepath.Join(book, "02.mp3")}
	for _, tc := range []struct {
		name   string
		folder string
		roots  []string
		files  []string
		tags   parsedAudiobook
		want   parsedAudiobook
	}{
		{
			name: "untagged book", folder: book, roots: []string{root}, files: parts,
			want: parsedAudiobook{Title: "The Book", Author: "Wave Author", Authors: []string{"Wave Author"},
				Narrator: "Ned Reader", Narrators: []string{"Ned Reader"}, Series: "Saga", SeriesPosition: "2"},
		},
		{
			name: "tags win", folder: book, roots: []string{root}, files: parts,
			tags: parsedAudiobook{Title: "Tag Title", Author: "Tag Author", Authors: []string{"Tag Author"},
				Narrator: "Tag Reader", Narrators: []string{"Tag Reader"}, Series: "Tag Saga", Year: 2001},
			want: parsedAudiobook{Title: "Tag Title", Author: "Tag Author", Authors: []string{"Tag Author"},
				Narrator: "Tag Reader", Narrators: []string{"Tag Reader"}, Series: "Tag Saga", Year: 2001},
		},
		{
			name: "position for the tagged series", folder: book, roots: []string{root}, files: parts,
			tags: parsedAudiobook{Title: "Tag Title", Series: "saga"},
			want: parsedAudiobook{Title: "Tag Title", Author: "Wave Author", Authors: []string{"Wave Author"},
				Narrator: "Ned Reader", Narrators: []string{"Ned Reader"}, Series: "saga", SeriesPosition: "2"},
		},
		{
			// The deepest library root places the book: Wave Author is no
			// longer two folders up.
			name: "nested library root", folder: filepath.Join(nested, "Wave Author", "1999 - The Book"), roots: []string{root, nested},
			files: []string{filepath.Join(nested, "Wave Author", "1999 - The Book", "01.mp3")},
			want:  parsedAudiobook{Title: "The Book", Author: "Wave Author", Authors: []string{"Wave Author"}, Year: 1999},
		},
		{
			name: "loose file in a library root", folder: filepath.Join(root, "1999 - Loose {Ned Reader}.mp3"), roots: []string{root},
			files: []string{filepath.Join(root, "1999 - Loose {Ned Reader}.mp3")},
			want:  parsedAudiobook{Title: "1999 - Loose {Ned Reader}"},
		},
	} {
		got := tc.tags
		got.applyFilesystemFallbacks(tc.folder, tc.roots, tc.files)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s:\n got %+v\nwant %+v", tc.name, got, tc.want)
		}
	}
}

func TestParseAudiobookPathFullNameConsecutiveSpaces(t *testing.T) {
	for _, tc := range []struct {
		in               string
		first, mid, last string
	}{
		{"john   doe", "John", "", "Doe"},
		{"JOHN  M  DOE", "John", "M", "Doe"},
		{"van  doe", "", "", "van Doe"},
	} {
		f, m, l := parseAudiobookPathFullName(tc.in)
		if f != tc.first || m != tc.mid || l != tc.last {
			t.Errorf("parseAudiobookPathFullName(%q) = (%q, %q, %q), want (%q, %q, %q)",
				tc.in, f, m, l, tc.first, tc.mid, tc.last)
		}
	}
}
