package jellycompat

import (
	"net/http"
	"strings"
)

// varyFields is the set of header names the Vary values of a response name,
// lower-cased.
func varyFields(header http.Header) map[string]bool {
	fields := map[string]bool{}
	for _, value := range header.Values("Vary") {
		for _, field := range strings.Split(value, ",") {
			if field = strings.ToLower(strings.TrimSpace(field)); field != "" {
				fields[field] = true
			}
		}
	}
	return fields
}
