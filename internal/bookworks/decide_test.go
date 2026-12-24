package bookworks

import "testing"

func seriesPosition(n float64) *float64 { return &n }

// The metadata rules must not collapse the shapes that a title match got wrong
// on a real library: series entries sharing a title prefix or named after the
// franchise, box sets, and the parts of one recording.
func TestMatchKeepsDifferentBooksApart(t *testing.T) {
	book := func(title, author, series string, index *float64) *edition {
		return &edition{title: title, author: personKey(author), series: series, seriesIndex: index}
	}
	one, two := seriesPosition(1), seriesPosition(2)
	tests := []struct {
		name string
		a, b *edition
		want rule
	}{
		{"same title and author", book("the long road", "Ada Marsh", "", nil), book("the long road", "Marsh, Ada", "", nil), ruleTitleAuthor},
		{"same series position", book("the long road", "A. B. Marsh", "Roads", one), book("roads 1 the long road", "A.B. Marsh", "Roads", one), ruleSeries},
		{"same title, another author", book("collected poems", "Ada Marsh", "", nil), book("collected poems", "Ben Ford", "", nil), 0},
		{"no author", book("collected poems", "", "", nil), book("collected poems", "", "", nil), 0},
		{"shared title prefix", book("roads", "Ada Marsh", "", nil), book("roads the second mile", "Ada Marsh", "", nil), 0},
		{"numbered volumes", book("roads 1", "Ada Marsh", "", nil), book("roads 2", "Ada Marsh", "", nil), 0},
		{"neighbors in a series", book("the long road", "Ada Marsh", "Roads", one), book("the short road", "Ada Marsh", "Roads", two), 0},
		{"box set at its first book's position", book("the long road", "Ada Marsh", "Roads", one), book("roads trilogy", "Ada Marsh", "Roads", one), 0},
		{"numbered box set", book("the long road", "Ada Marsh", "Roads", one), book("roads books 1 3", "Ada Marsh", "Roads", one), 0},
		{"parts of one recording", book("the long road part 1", "Ada Marsh", "Roads", one), book("the long road part 2", "Ada Marsh", "Roads", one), 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := new(state).match(tt.a, tt.b, nil, nil); got != tt.want {
				t.Errorf("match = %d, want %d", got, tt.want)
			}
			if got := new(state).match(tt.b, tt.a, nil, nil); got != tt.want {
				t.Errorf("reversed match = %d, want %d", got, tt.want)
			}
		})
	}
}
