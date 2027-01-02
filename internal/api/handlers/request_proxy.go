package handlers

import (
	"net/http"
)

// RequestBaseURL is the client-facing origin (scheme and host) of a request,
// with forwarding headers counted as clientip.RequestOrigin counts them. The v2
// listener uses it to build the same absolute URLs the v1 handlers build.
func RequestBaseURL(r *http.Request) string { return requestBaseURL(r) }
