// Package pgurl handles query strings in PostgreSQL connection URLs.
package pgurl

import (
	"net/url"
	"strings"
)

// Query preserves literal plus signs, as pgx and libpq do. URL.Query
// otherwise treats them as spaces in a form submission.
func Query(u *url.URL) url.Values {
	v := *u
	v.RawQuery = strings.ReplaceAll(u.RawQuery, "+", "%2B")
	return v.Query()
}

// Encode escapes spaces as %20. Values.Encode already escapes literal
// plus signs as %2B, so every remaining plus represents a space.
func Encode(values url.Values) string {
	return strings.ReplaceAll(values.Encode(), "+", "%20")
}
