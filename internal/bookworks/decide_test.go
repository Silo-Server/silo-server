package bookworks

import "testing"

func seriesPosition(n float64) *float64 { return &n }

// The metadata rules must not collapse the shapes that a title match got wrong
// on a real library: series entries sharing a title prefix or named after the
// franchise, box sets, and the parts of one recording.
func TestMatchKeepsDifferentBooksApart(t *testing.T) {
	book := func(title, author, series string, index *float64) *edition {
		return &edition{title: title, titleNormalized: titleKey(title), author: author, seriesName: series, seriesIndex: index}
	}
	one, two := seriesPosition(1), seriesPosition(2)
	tests := []struct {
		name string
		a, b *edition
		want rule
	}{
		{"same title and author", book("The Long Road", "Ada Marsh", "", nil), book("The long road!", "Marsh, Ada", "", nil), ruleTitleAuthor},
		{"same series position", book("The Long Road", "A. B. Marsh", "Roads", one), book("Roads 1: The Long Road", "A.B. Marsh", "roads", one), ruleSeries},
		{"same title, another author", book("Collected Poems", "Ada Marsh", "", nil), book("Collected Poems", "Ben Ford", "", nil), noRule},
		{"no author", book("Collected Poems", "", "", nil), book("Collected Poems", "", "", nil), noRule},
		{"shared title prefix", book("Roads", "Ada Marsh", "", nil), book("Roads: The Second Mile", "Ada Marsh", "", nil), noRule},
		{"numbered volumes", book("Roads 1", "Ada Marsh", "", nil), book("Roads 2", "Ada Marsh", "", nil), noRule},
		{"neighbors in a series", book("The Long Road", "Ada Marsh", "Roads", one), book("The Short Road", "Ada Marsh", "Roads", two), noRule},
		{"box set at its first book's position", book("The Long Road", "Ada Marsh", "Roads", one), book("Roads Trilogy", "Ada Marsh", "Roads", one), noRule},
		{"numbered box set", book("The Long Road", "Ada Marsh", "Roads", one), book("Roads, Books 1-3", "Ada Marsh", "Roads", one), noRule},
		{"parts of one recording", book("The Long Road, Part 1", "Ada Marsh", "Roads", one), book("The Long Road, Part 2", "Ada Marsh", "Roads", one), noRule},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := (&state{edition: tt.a}).match(tt.b); got != tt.want {
				t.Errorf("match = %d, want %d", got, tt.want)
			}
			if got := (&state{edition: tt.b}).match(tt.a); got != tt.want {
				t.Errorf("reversed match = %d, want %d", got, tt.want)
			}
		})
	}
}
