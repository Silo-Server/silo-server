package httpetag

import (
	"errors"
	"testing"
)

func TestParseList(t *testing.T) {
	cases := []struct {
		in   string
		want []EntityTag
		star bool
		bad  bool
	}{
		{in: `*`, star: true},
		{in: ` * `, star: true},
		{in: `"a"`, want: []EntityTag{{Opaque: "a"}}},
		{in: `"a", "b"`, want: []EntityTag{{Opaque: "a"}, {Opaque: "b"}}},
		{in: `"a",W/"b"`, want: []EntityTag{{Opaque: "a"}, {Opaque: "b", Weak: true}}},
		{in: "\t\"a\"\t,  \t\"b\"  ", want: []EntityTag{{Opaque: "a"}, {Opaque: "b"}}}, // OWS
		{in: `,"a",,"b",`, want: []EntityTag{{Opaque: "a"}, {Opaque: "b"}}},            // empty elements
		{in: `, ,`, want: nil},                                                         // all empty: empty list
		{in: ``, want: nil},
		{in: `"a", *`, bad: true}, // "*" only as the whole field
		{in: `*, "a"`, bad: true},
		{in: `**`, bad: true},
		{in: `"a", b`, bad: true},  // unquoted token in a list
		{in: `"a" "b"`, bad: true}, // missing comma
		{in: `"a";"b"`, bad: true},
		{in: `"a" x`, bad: true}, // trailing garbage
		{in: `"a"", "b"`, bad: true},
		{in: `"a,b", W/"c,d"`, want: []EntityTag{{Opaque: "a,b"}, {Opaque: "c,d", Weak: true}}}, // commas inside quotes
	}
	for _, c := range cases {
		tags, star, err := ParseList(c.in)
		if c.bad {
			if !errors.Is(err, ErrMalformed) {
				t.Errorf("ParseList(%q) = %+v, %v, %v; want ErrMalformed", c.in, tags, star, err)
			}
			continue
		}
		if err != nil || star != c.star || len(tags) != len(c.want) {
			t.Errorf("ParseList(%q) = %+v, %v, %v; want %+v, %v", c.in, tags, star, err, c.want, c.star)
			continue
		}
		for i := range tags {
			if tags[i] != c.want[i] {
				t.Errorf("ParseList(%q)[%d] = %+v, want %+v", c.in, i, tags[i], c.want[i])
			}
		}
	}
}

func TestEntityTagComparison(t *testing.T) {
	s := EntityTag{Opaque: "1"}
	w := EntityTag{Opaque: "1", Weak: true}
	other := EntityTag{Opaque: "2"}
	if !StrongMatch(s, s) || StrongMatch(s, w) || StrongMatch(w, w) || StrongMatch(s, other) {
		t.Fatal("strong comparison: only two strong tags with equal text match")
	}
	if !WeakMatch(s, s) || !WeakMatch(s, w) || !WeakMatch(w, w) || WeakMatch(s, other) {
		t.Fatal("weak comparison: equal text matches regardless of weakness")
	}
}
