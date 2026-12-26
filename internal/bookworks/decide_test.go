package bookworks

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/contentid"
)

func seriesPosition(n float64) *float64 { return &n }

// The metadata rules must not collapse the shapes that a title match got wrong
// on a real library: series entries sharing a title prefix or named after the
// franchise, box sets, and the parts of one recording.
func TestMatchKeepsDifferentBooksApart(t *testing.T) {
	book := func(title, author, series string, index *float64) *edition {
		return &edition{title: normalizedTitle(title), written: title, author: personKey(author), series: series, seriesIndex: index, inLibrary: true}
	}
	isbn := func(e *edition) *edition {
		e.editionIDs = map[string]string{"isbn": "1"}
		return e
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
		{"same series position, another title", book("harbor", "Ada Marsh", "Roads", one), book("tides", "Ada Marsh", "Roads", one), 0},
		{"same series position, only the series' name", book("roads", "Ada Marsh", "Roads", one), book("roads harbor", "Ada Marsh", "Roads", one), 0},
		{"same series position, one word after the series' name", book("Roads Special", "Ada Marsh", "Roads", one), book("Harbor Special", "Ada Marsh", "Roads", one), 0},
		{"same series position, the series and a subtitle", book("Harbor (Roads Book 1)", "Ada Marsh", "Roads", one), book("Harbor: By the Sea", "Ada Marsh", "Roads", one), ruleSeries},
		{"same series position, no title", book("", "Ada Marsh", "Roads", one), book("harbor", "Ada Marsh", "Roads", one), 0},
		{"same series position, the series named after its first book", book("roads", "Ada Marsh", "Roads", one), book("Roads: A Novel (Roads Series Book 1)", "Ada Marsh", "Roads", one), ruleSeries},
		{"same series position between two volumes", book("Roads 1.5: Harbor", "Ada Marsh", "Roads", seriesPosition(1.5)), book("harbor", "Ada Marsh", "Roads", seriesPosition(1.5)), ruleSeries},
		{"neighbors in a series", book("the long road", "Ada Marsh", "Roads", one), book("the short road", "Ada Marsh", "Roads", two), 0},
		{"box set at its first book's position", book("the long road", "Ada Marsh", "Roads", one), book("roads trilogy", "Ada Marsh", "Roads", one), 0},
		{"numbered box set", book("the long road", "Ada Marsh", "Roads", one), book("roads books 1 3", "Ada Marsh", "Roads", one), 0},
		{"a set and a volume whose number is written almost like it", book("Roads 1-4", "Ada Marsh", "", nil), book("Roads 1.4", "Ada Marsh", "", nil), 0},
		{"one title, its numbers separated in two ways", book("The 9-11 Road", "Ada Marsh", "", nil), book("The 9/11 Road", "Ada Marsh", "", nil), ruleTitleAuthor},
		{"parts of one recording", book("the long road part 1", "Ada Marsh", "Roads", one), book("the long road part 2", "Ada Marsh", "Roads", one), 0},
		{"one ISBN, a subtitle", isbn(book("the long road", "Ada Marsh", "", nil)), isbn(book("the long road a journey", "Ada Marsh", "", nil)), ruleEditionID},
		{"one ISBN, the series in front", isbn(book("the long road", "Ada Marsh", "", nil)), isbn(book("roads book 1 the long road", "Ada Marsh", "", nil)), ruleEditionID},
		{"one ISBN, an article and a format", isbn(book("the long road", "Ada Marsh", "", nil)), isbn(book("long road unabridged", "Ada Marsh", "", nil)), ruleEditionID},
		{"one ISBN, no author", isbn(book("the long road", "Ada Marsh", "", nil)), isbn(book("long road", "", "", nil)), ruleEditionID},
		{"one ISBN, no title", isbn(book("the long road", "Ada Marsh", "", nil)), isbn(book("", "Ada Marsh", "", nil)), ruleEditionID},
		{"one ISBN, another title", isbn(book("harbor", "Ada Marsh", "", nil)), isbn(book("tides", "Ada Marsh", "", nil)), 0},
		{"one ISBN, one word in common", isbn(book("the long road", "Ada Marsh", "", nil)), isbn(book("the short road", "Ada Marsh", "", nil)), 0},
		{"one ISBN, a title that says nothing", isbn(book("the audiobook", "Ada Marsh", "", nil)), isbn(book("harbor", "Ada Marsh", "", nil)), 0},
		{"one ISBN, another author", isbn(book("the long road", "Ada Marsh", "", nil)), isbn(book("the long road", "Ben Ford", "", nil)), 0},
		{"one ISBN on neighbors in a series", isbn(book("the long road", "Ada Marsh", "Roads", one)), isbn(book("the short road", "Ada Marsh", "Roads", two)), 0},
		{"one ISBN on a box set and its first book", isbn(book("the long road", "Ada Marsh", "", nil)), isbn(book("roads trilogy", "Ada Marsh", "", nil)), 0},
		{"one ISBN, another spelling", isbn(book("Härbor II vs. the Sea", "Ada Marsh", "", nil)), isbn(book("harbor 2 versus the sea", "Ada Marsh", "", nil)), ruleEditionID},
		{"one ISBN on a book and its sequel", isbn(book("harbor", "Ada Marsh", "", nil)), isbn(book("Harbor II: A Novel", "Ada Marsh", "", nil)), 0},
		{"one ISBN on two sets", isbn(book("Roads 1-3", "Ada Marsh", "", nil)), isbn(book("Roads: Books 1-3 Box Set", "Ada Marsh", "", nil)), ruleEditionID},
		{"one ISBN on two sets of other books", isbn(book("Roads 1-3", "Ada Marsh", "", nil)), isbn(book("Roads: Books 1-4 Box Set", "Ada Marsh", "", nil)), 0},
		{"one ISBN, the series is a trilogy", isbn(book("Harbor (The Roads Trilogy, Book 2)", "Ada Marsh", "", nil)), isbn(book("harbor", "Ada Marsh", "", nil)), ruleEditionID},
		{"one ISBN, a collection of stories", isbn(book("Harbor: A Collection of Stories", "Ada Marsh", "", nil)), isbn(book("harbor", "Ada Marsh", "", nil)), ruleEditionID},
		{"one ISBN on numbered volumes", isbn(book("roads 1", "Ada Marsh", "", nil)), isbn(book("roads 2", "Ada Marsh", "", nil)), 0},
	}
	for _, set := range []string{
		"Harbor 1-4", "Harbor 0.5-3", "Harbor, Volumes 1-4", "Harbor Books 1 to 3", "Harbor (Books 1, 2 & 3)", "Harbor Bundle", "Harbor: 2 Book Bundle", "Harbor Boxed Set",
		"Harbor Omnibus", "Harbor (Complete)", "Harbor: The Complete Series", "Harbor: Publisher's Pack", "Harbor (Book 1) and Tides (Book 2)", "Harbor (1 of 5)", "Harbor, Part 1 of 2", "Harbor Part 2", "Summary of Harbor",
	} {
		tests = append(tests, struct {
			name string
			a, b *edition
			want rule
		}{"one ISBN on a book and " + set, isbn(book("harbor", "Ada Marsh", "Harbor", one)), isbn(book(set, "Ada Marsh", "Harbor", one)), 0})
	}
	match := func(a, b *edition) rule {
		if edges := new(state).edges([]*edition{a, b}, make([]workNames, 2)); len(edges) > 0 {
			return edges[0].rule
		}
		return 0
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := match(tt.a, tt.b); got != tt.want {
				t.Errorf("match = %d, want %d", got, tt.want)
			}
			if got := match(tt.b, tt.a); got != tt.want {
				t.Errorf("reversed match = %d, want %d", got, tt.want)
			}
		})
	}
}

// The scheme is frozen, so one ISBN must give one work ID however it is stored,
// and a value that is no ISBN none.
func TestLocalIDsUseTheCanonicalISBN(t *testing.T) {
	ids := func(isbn string) []string {
		return localIDs(&edition{editionIDs: map[string]string{"isbn": isbn}, rootPath: "/books/a"})
	}
	if long, short := ids("9780306406157"), ids("0-306-40615-2"); len(long) != 2 || !slices.Equal(long, short) {
		t.Errorf("ISBN-13 and ISBN-10 of one edition derive %q and %q", long, short)
	}
	if got := ids("unknown"); len(got) != 1 {
		t.Errorf("a value that is no ISBN derives %q, want the path ID alone", got)
	}
}

// One author's books can share a title that says nothing, such as the series'
// name. Each call for one of them decides on all.
func BenchmarkDecideOneTitle(b *testing.B) {
	const count = 2000
	library := func(settled bool) *state {
		st := &state{editions: make(map[string]*edition), works: make(map[string]*work), taken: make(map[string]bool)}
		for i := range count {
			e := &edition{
				id: fmt.Sprintf("e%d", i), kind: kindAudiobook, title: "roads", author: "adamarsh", series: "roads",
				seriesIndex: seriesPosition(float64(i)), createdAt: time.Unix(int64(i), 0), inLibrary: true, rootPath: fmt.Sprintf("/books/%d", i),
			}
			if i%2 == 0 {
				e.claims = []claim{newClaim(contentid.ProviderOpenLibrary, fmt.Sprintf("OL%dW", i+1), "", time.Time{})}
			}
			if settled {
				e.workID, e.linkSource = localIDs(e)[0], "single"
				if len(e.claims) > 0 {
					e.workID = e.claims[0].contentID
				}
				st.works[e.workID], st.taken[e.workID] = &work{id: e.workID, createdAt: e.createdAt, anchoredAt: time.Unix(count, 0)}, true
			}
			st.editions[e.id] = e
		}
		return st
	}
	for _, settled := range []bool{false, true} {
		b.Run(fmt.Sprintf("settled=%v", settled), func(b *testing.B) {
			for b.Loop() {
				b.StopTimer()
				st := library(settled)
				b.StartTimer()
				if groups := st.decide(); len(groups) != count {
					b.Fatalf("%d books of different positions became %d", count, len(groups))
				}
			}
		})
	}
}
