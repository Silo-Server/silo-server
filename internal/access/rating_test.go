package access

import (
	"reflect"
	"testing"
)

// normalizeCase is one raw content rating and the system/age it must resolve
// to. A wrong age silently changes what a child can see, so every rung of every
// ladder Normalize claims to know is pinned here.
type normalizeCase struct {
	raw    string
	system string
	age    int
}

// TestAgeForCeilingAdmitsTheWholeUSTier pins the ceilings profiles already
// carry. Before ages, a US ceiling admitted every US rating of the same rank,
// and both clients label the ceilings that way ("PG-13 / TV-14"): a PG-13
// ceiling that stopped admitting TV-14 would silently hide most series from
// every existing restricted profile.
func TestAgeForCeilingAdmitsTheWholeUSTier(t *testing.T) {
	want := map[string]int{
		"G": 0, "TV-Y": 0, "TV-G": 0,
		"PG": 8, "TV-Y7": 8, "TV-Y7-FV": 8, "TV-PG": 8,
		"PG-13": 14, "TV-14": 14, "US:PG-13": 14,
		"R": 18, "NC-17": 18, "TV-MA": 18, "Rated R": 18,
	}
	for ceiling, wantAge := range want {
		age, ok := AgeForCeiling(ceiling)
		if !ok || age == nil || *age != wantAge {
			t.Errorf("AgeForCeiling(%q) = (%v, %v), want %d", ceiling, age, ok, wantAge)
		}
	}

	tiers := [][]string{
		{"G", "TV-Y", "TV-G"},
		{"PG", "TV-Y7", "TV-PG"},
		{"PG-13", "TV-14"},
		{"R", "NC-17", "TV-MA"},
	}
	for i, tier := range tiers {
		for _, ceiling := range tier {
			for j, other := range tiers {
				for _, rating := range other {
					if got, want := RatingAllowed(rating, ceiling), j <= i; got != want {
						t.Errorf("RatingAllowed(%q, %q) = %v, want %v", rating, ceiling, got, want)
					}
				}
			}
		}
	}
}

// TestNormalizeCountryPrefix pins both ways a country code is attached to a
// rating: Kodi/Radarr write "DE:16", Jellyfin writes "DE-16" and "SE-7". The
// dashed form must not swallow the rungs that are themselves written with a
// dash after two letters (TV-MA, PG-13, NC-17, MA-15+, UA-13+).
func TestNormalizeCountryPrefix(t *testing.T) {
	cases := []normalizeCase{
		{"SE-7", systemAge, 7},
		{"se-15", systemAge, 15},
		{"SE - 11", systemAge, 11},
		{"DE-16", systemFSK, 16},
		{"DEU-16", systemFSK, 16},
		{"GB-12A", systemBBFC, 12},
		{"US-PG-13", systemMPAA, 13},
		{"US-TV-MA", systemUSTV, 17},
		{"AU-M", systemACB, 15},
		{"MA-15+", systemACB, 15},
		{"UA-13+", systemCBFC, 13},
		{"PG-12", systemEirin, 12},
		{"UA-18", systemAge, 18},
		{"MA-16", systemAge, 16},
		{"FR-–16", systemCNC, 16},
	}
	for _, tc := range cases {
		system, age, ok := Normalize(tc.raw)
		if !ok || age == nil || system != tc.system || *age != tc.age {
			t.Errorf("Normalize(%q) = (%q, %v, %v), want (%q, %d, true)", tc.raw, system, age, ok, tc.system, tc.age)
		}
	}

	// Each of these would resolve to a younger age than it means if the dash
	// were stripped carelessly, so it must stay unrecognized:
	//   - "PG-15": PG opens dashed rungs, so this is a rating, not Papua New Guinea.
	//   - "NZ-M": New Zealand's M is 16; another country's ladder must not answer
	//     for it (Australia's M is 15).
	//   - "GB-AA": the old British AA was 14; Mexico's AA means all ages.
	//   - "ZZ-7": ZZ is no country, so 7 is not known to be an age.
	//   - "HK-第3級": Hong Kong's Category III is adults only; folding away the
	//     letters Silo cannot read would leave a bare 3.
	//   - "DE-1６": dropping the full-width digit would leave a bare 1.
	for _, raw := range []string{"PG-15", "NZ-M", "GB-AA", "ZZ-7", "HK-第3級", "DE-1６"} {
		if _, age, ok := Normalize(raw); ok {
			t.Errorf("Normalize(%q) = (%v, true), want unrecognized", raw, age)
		}
	}
}

func TestRatingAllowed(t *testing.T) {
	cases := []struct {
		rating  string
		ceiling string
		want    bool
	}{
		// An empty ceiling is no ceiling at all.
		{"NC-17", "", true},
		{"", "", true},

		{"PG-13", "PG-13", true},
		{"R", "PG-13", false},
		{"NC-17", "R", true},
		{"TV-14", "PG-13", true},

		// Across systems: the whole point of the age axis.
		{"15", "FSK 16", true},
		{"FSK 18", "15", false},
		{"PG-13", "FSK 16", true},
		{"TV-MA", "FSK 16", false},
		{"MA15+", "R", true},
		// An R ceiling admits its whole tier, NC-17 (18) included, so it
		// admits the other ladders' adult rung too.
		{"R18+", "R", true},
		{"15", "PG-13", false},

		// A rating or ceiling with no age blocks.
		{"NR", "R", false},
		{"banana", "R", false},
		{"R", "NR", false},
		{"R", "banana", false},
		{"", "R", false},

		// A whitespace-only ceiling is a SET ceiling nothing resolves under,
		// not an absent one: max_content_rating is free text on both profile
		// APIs, and a stored " " must keep blocking rather than admit the
		// whole catalog.
		{"G", " ", false},
		{"G", "\t", false},
	}
	for _, tc := range cases {
		if got := RatingAllowed(tc.rating, tc.ceiling); got != tc.want {
			t.Errorf("RatingAllowed(%q, %q) = %v, want %v", tc.rating, tc.ceiling, got, tc.want)
		}
	}
}

func TestCompatibleCeilings(t *testing.T) {
	cases := []struct {
		ceiling string
		want    []string
	}{
		// No ceiling means no predicate at all.
		{"", nil},
		// A ceiling with no usable age is compatible with nothing. Whitespace
		// is one of those, not an absent ceiling (see HasCeiling).
		{"NR", []string{}},
		{"   ", []string{}},

		{"G", []string{"G", "TV-Y", "TV-G", "0"}},
		{"TV-Y7", []string{"G", "TV-Y", "TV-G", "PG", "TV-Y7", "TV-PG", "0", "1", "2", "3", "4", "5", "6", "7", "8"}},
		// An age ceiling below a US tier's top excludes that whole tier.
		{"FSK 16", []string{
			"G", "TV-Y", "TV-G", "PG", "TV-Y7", "TV-PG", "PG-13", "TV-14",
			"0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11", "12", "13", "14", "15", "16",
		}},
	}
	for _, tc := range cases {
		got := CompatibleCeilings(tc.ceiling)
		if tc.want == nil {
			if got != nil {
				t.Errorf("CompatibleCeilings(%q) = %v, want nil", tc.ceiling, got)
			}
			continue
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("CompatibleCeilings(%q) = %v, want %v", tc.ceiling, got, tc.want)
		}
	}
}

// TestStricterCeilingOnlyTightens pins the combination rule the policy scope
// resolver relies on: an override can never widen a ceiling, and a ceiling that
// resolves to no age at all wins because it blocks everything.
func TestStricterCeilingOnlyTightens(t *testing.T) {
	cases := []struct{ a, b, want string }{
		{"", "", ""},
		{"PG-13", "", "PG-13"},
		{"", "PG-13", "PG-13"},
		// Only "" is "no ceiling" (see HasCeiling): whitespace is a set
		// ceiling that resolves to nothing, so it blocks and therefore wins.
		{"  ", "PG", "  "},
		{"PG", "  ", "  "},
		{"PG", "PG-13", "PG"},
		// Cross-system: FSK 16 (16) is stricter than BBFC 18.
		{"18", "FSK 16", "FSK 16"},
		// The age ceilings the profile UI offers are exactly the values the old
		// US-only rank table could not rank, and they must still tighten.
		{"PG", "15", "PG"},
		{"TV-14", "12", "12"},
		// An unusable ceiling blocks everything, so it is the strictest value.
		{"PG-13", "banana", "banana"},
		{"banana", "NR", "banana"},
	}
	for _, tc := range cases {
		if got := StricterCeiling(tc.a, tc.b); got != tc.want {
			t.Errorf("StricterCeiling(%q, %q) = %q, want %q", tc.a, tc.b, got, tc.want)
		}
	}
}
