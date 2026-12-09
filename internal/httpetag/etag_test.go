package httpetag

import (
	"errors"
	"regexp"
	"testing"
)

func TestParse(t *testing.T) {
	cases := []struct {
		in   string
		want EntityTag
		bad  bool
	}{
		{in: `"abc"`, want: EntityTag{Opaque: "abc"}},
		{in: `W/"abc"`, want: EntityTag{Opaque: "abc", Weak: true}},
		{in: `""`, want: EntityTag{}},
		{in: "\"\xc3\xa9\"", want: EntityTag{Opaque: "\xc3\xa9"}}, // obs-text bytes
		{in: `"!#$%&'()*+-./:;<=>?@[\]^_{|}~"`, want: EntityTag{Opaque: `!#$%&'()*+-./:;<=>?@[\]^_{|}~`}},
		{in: `abc`, bad: true},                        // unquoted token
		{in: `"abc"x`, bad: true},                     // trailing garbage
		{in: `"abc" `, bad: true},                     // whitespace is the list parser's job
		{in: `"a"b"`, bad: true},                      // DQUOTE inside
		{in: `"a b"`, bad: true},                      // SP is not etagc
		{in: `"a,b"`, want: EntityTag{Opaque: "a,b"}}, // comma is etagc: quotes delimit list elements
		{in: "\"a\tb\"", bad: true},                   // HTAB is not etagc
		{in: "\"a\x7fb\"", bad: true},                 // DEL is not etagc
		{in: `w/"abc"`, bad: true},                    // weak prefix is case-sensitive (%s"W/")
		{in: `W/abc`, bad: true},                      // weak prefix without quotes
		{in: `"`, bad: true},                          // lone quote
		{in: ``, bad: true},                           // empty
		{in: `*`, bad: true},                          // wildcard is not an entity-tag
		{in: `W/`, bad: true},                         // weak prefix alone
		{in: `"abc`, bad: true},                       // unterminated
		{in: ` "abc"`, bad: true},                     // leading whitespace
		{in: `"abc","def"`, bad: true},                // a list is not one tag
		{in: "W/\"\xff\"", want: EntityTag{Opaque: "\xff", Weak: true}},
	}
	for _, c := range cases {
		got, err := Parse(c.in)
		if c.bad {
			if !errors.Is(err, ErrMalformed) {
				t.Errorf("Parse(%q) = %+v, %v; want ErrMalformed", c.in, got, err)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("Parse(%q) = %+v, %v; want %+v", c.in, got, err, c.want)
		}
	}
}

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

func TestWeakContentTag(t *testing.T) {
	tag := WeakContentTag([]byte("body"))
	if wire := tag.String(); !regexp.MustCompile(`^W/"[0-9a-f]{32}"$`).MatchString(wire) {
		t.Fatalf("WeakContentTag wire form %q, want W/\"<32 hex>\"", wire)
	}
	if WeakContentTag([]byte("body")) != tag || WeakContentTag([]byte("other")) == tag {
		t.Fatal("WeakContentTag must be stable for equal bytes and differ for other bytes")
	}
}

func TestIfNoneMatch(t *testing.T) {
	current := EntityTag{Opaque: "v1"}
	cases := []struct {
		field string
		want  bool
		bad   bool
	}{
		{field: `*`, want: true},
		{field: `W/"v1"`, want: true}, // weak comparison
		{field: `"v0", "v1"`, want: true},
		{field: `"v2"`},
		{field: ``},
		{field: `v1`, bad: true},
	}
	for _, c := range cases {
		got, err := IfNoneMatch(c.field, current)
		if c.bad {
			if !errors.Is(err, ErrMalformed) {
				t.Errorf("IfNoneMatch(%q) = %v, %v; want ErrMalformed", c.field, got, err)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("IfNoneMatch(%q) = %v, %v; want %v", c.field, got, err, c.want)
		}
	}
}
