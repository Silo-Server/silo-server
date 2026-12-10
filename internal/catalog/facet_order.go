package catalog

import (
	"bytes"
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"
	"unicode"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

// facetOrder is the order of the database's default collation. A live facet
// query keeps the first catalogFacetMaxValues values in that order (ORDER BY
// ... LIMIT), and a facet snapshot keeps the same ones: each library's first
// catalogFacetMaxValues, then the first catalogFacetMaxValues of their union,
// which needs the order in Go.
//
// The C and POSIX collations and the builtin provider order by byte. Other
// collations order by the Unicode collation algorithm for the collation's
// language. glibc's locales, the usual libc provider, also skip spaces,
// punctuation and symbols until two values tie without them; ICU's do not.
// It ordered 1,273 names mixing case, accents, punctuation, digits and a few
// Greek, Cyrillic, Hebrew and CJK ones exactly as glibc 2.41's en_US.UTF-8
// does. It is not glibc's table, though, so a list longer than
// catalogFacetMaxValues can still keep a different last value or two.
type facetOrder struct {
	bytes       bool
	ignorePunct bool
	tag         language.Tag
	// collators holds *collate.Collator, which one goroutine uses at a time.
	collators *sync.Pool
}

// defaultFacetOrder is the order before the database's collation is known:
// glibc's en_US.UTF-8, the collation of the official PostgreSQL images.
var defaultFacetOrder = newFacetOrder("c", "en_US.UTF-8", "")

// newFacetOrder returns the order of a database whose default collation is
// collation under provider (pg_database.datlocprovider: b builtin, c libc,
// i ICU). An ICU database orders by icuLocale (datlocale, or daticulocale
// before PostgreSQL 17); its datcollate is only the libc fallback.
func newFacetOrder(provider, collation, icuLocale string) *facetOrder {
	name := strings.ToLower(collation)
	cLocale := name == "c" || name == "posix" || strings.HasPrefix(name, "c.")
	if provider == "b" || (provider != "i" && cLocale) {
		return &facetOrder{bytes: true}
	}
	// en_US.UTF-8 names English (United States); an ICU locale is a
	// language tag such as sv-SE, possibly with @keywords.
	locale := strings.SplitN(collation, ".", 2)[0]
	if provider == "i" {
		locale = strings.SplitN(icuLocale, "@", 2)[0]
	}
	tag, err := language.Parse(strings.ReplaceAll(locale, "_", "-"))
	if err != nil || locale == "" {
		tag = language.English
	}
	return &facetOrder{ignorePunct: provider != "i", tag: tag, collators: &sync.Pool{}}
}

// detectFacetOrder reads the database's default collation. The ICU locale
// column is datlocale from PostgreSQL 17 and daticulocale in 15 and 16, so it
// is read by name from the row.
func detectFacetOrder(ctx context.Context, q rowQuerier) (*facetOrder, error) {
	rows, err := q.Query(ctx, `
		SELECT datlocprovider::text, datcollate,
			COALESCE(to_jsonb(d)->>'datlocale', to_jsonb(d)->>'daticulocale', '')
		FROM pg_database d
		WHERE datname = current_database()`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	order := defaultFacetOrder
	for rows.Next() {
		var provider, collation, icuLocale string
		if err := rows.Scan(&provider, &collation, &icuLocale); err != nil {
			return nil, err
		}
		order = newFacetOrder(provider, collation, icuLocale)
	}
	return order, rows.Err()
}

// facetSortKey is a value and its keys in a facetOrder.
type facetSortKey struct {
	base, full []byte
	value      string
}

// keys returns the sort keys of values. A byte order needs none.
func (o *facetOrder) keys(values []string) []facetSortKey {
	keys := make([]facetSortKey, len(values))
	if o.bytes {
		for i, value := range values {
			keys[i].value = value
		}
		return keys
	}
	collator, ok := o.collators.Get().(*collate.Collator)
	if !ok {
		collator = collate.New(o.tag)
	}
	defer o.collators.Put(collator)
	var buf collate.Buffer
	size := 0
	for i, value := range values {
		keys[i] = facetSortKey{full: collator.KeyFromString(&buf, value), value: value}
		if o.ignorePunct {
			keys[i].base = collator.KeyFromString(&buf, strings.Map(dropPunct, value))
		}
		size += len(keys[i].full) + len(keys[i].base)
	}
	// The keys point into buf's growing arrays; copy them into one that
	// fits, so a snapshot keeps only the keys.
	arena := make([]byte, 0, size)
	for i := range keys {
		arena = append(arena, keys[i].full...)
		keys[i].full = arena[len(arena)-len(keys[i].full) : len(arena) : len(arena)]
		if keys[i].base != nil {
			arena = append(arena, keys[i].base...)
			keys[i].base = arena[len(arena)-len(keys[i].base) : len(arena) : len(arena)]
		}
	}
	return keys
}

// first sorts values in o, drops repeats and keeps the first
// catalogFacetMaxValues. It may reorder values.
func (o *facetOrder) first(values []string) []string {
	if o.bytes {
		slices.Sort(values)
		values = slices.Compact(values)
		if len(values) > catalogFacetMaxValues {
			// A copy, so a snapshot keeps only the values it holds and the
			// rest can be freed.
			return slices.Clone(values[:catalogFacetMaxValues])
		}
		return slices.Clip(values)
	}
	return firstFacetKeys(o.keys(values))
}

// compareFacetKeys orders two values by their sort keys. PostgreSQL breaks a
// tie between unequal values by byte order.
func compareFacetKeys(a, b facetSortKey) int {
	return cmp.Or(bytes.Compare(a.base, b.base), bytes.Compare(a.full, b.full), strings.Compare(a.value, b.value))
}

// firstFacetKeys sorts keys, drops repeated values and returns the first
// catalogFacetMaxValues values. It reorders keys.
func firstFacetKeys(keys []facetSortKey) []string {
	slices.SortFunc(keys, compareFacetKeys)
	return mergeFirstFacetKeys([][]facetSortKey{keys})
}

// mergeFirstFacetKeys merges lists, each sorted by compareFacetKeys, drops
// repeated values and returns the first catalogFacetMaxValues values.
func mergeFirstFacetKeys(lists [][]facetSortKey) []string {
	out := make([]string, 0, catalogFacetMaxValues)
	heads := make([]int, len(lists))
	for len(out) < catalogFacetMaxValues {
		best := -1
		var bestKey facetSortKey
		for i, list := range lists {
			if heads[i] >= len(list) {
				continue
			}
			if key := list[heads[i]]; best < 0 || compareFacetKeys(key, bestKey) < 0 {
				best, bestKey = i, key
			}
		}
		if best < 0 {
			break
		}
		// Every list holding the value moves past it, so a value many
		// libraries share costs one pass rather than one per library.
		value := bestKey.value
		for i, list := range lists {
			for heads[i] < len(list) && list[heads[i]].value == value {
				heads[i]++
			}
		}
		out = append(out, value)
	}
	return slices.Clip(out)
}

// dropPunct drops the spaces, punctuation and symbols glibc's locales skip
// at first.
func dropPunct(r rune) rune {
	if unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) {
		return -1
	}
	return r
}
