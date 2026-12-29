package bookid

import "strings"

// IsASINProvider reports whether a lowercase provider key names an ASIN
// or an Audible ASIN. Ebook and manga lookups exclude both.
func IsASINProvider(provider string) bool {
	normalized := strings.ReplaceAll(strings.ReplaceAll(provider, "_", ""), "-", "")
	return normalized == "asin" || normalized == "audibleasin"
}
