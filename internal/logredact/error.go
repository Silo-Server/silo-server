package logredact

import (
	"fmt"
	"reflect"
	"regexp"
	"strings"
)

// ErrorText returns an error's message for a log line, without credentials.
// Requested URLs inside the chain are sanitized with SanitizeURLError, the
// same helper transport errors pass through elsewhere, so signed stream URLs
// and query-string tokens are not logged. Secret key=value pairs left in plain
// text, such as a plugin's gRPC status description, are masked with
// RedactSecretAssignments. A URL quoted in the text rather than carried as a
// *url.Error (a presigned S3 URL in an SDK error, say) loses its query,
// fragment and userinfo, and SanitizeText masks userinfo in other schemes'
// URLs. A typed-nil pointer that satisfies error is recorded as a placeholder
// instead of calling Error on a nil receiver, and a panicking Error method is
// contained.
func ErrorText(err error) (text string) {
	if rv := reflect.ValueOf(err); rv.Kind() == reflect.Pointer && rv.IsNil() {
		return fmt.Sprintf("<nil %T>", err)
	}
	defer func() {
		if r := recover(); r != nil {
			text = fmt.Sprintf("<%T: Error panicked>", err)
		}
	}()
	msg := SanitizeURLError(err).Error()
	msg = urlInText.ReplaceAllStringFunc(msg, sanitizeURLToken)
	return SanitizeText(RedactSecretAssignments(msg))
}

// urlInText matches an http(s) URL token inside free text. It takes the
// whole non-space run, so text glued to a query or fragment is dropped with
// it, and anything unparseable fails closed.
var urlInText = regexp.MustCompile(`(?i)https?://\S+`)

// sanitizeURLToken removes the userinfo, query and fragment of a URL token
// and masks signed-token path segments. Trailing quotes and punctuation, such
// as the `":` after a *url.Error's quoted URL, stay outside the URL so they
// are neither escaped into its path nor make it unparseable; a run of
// punctuation cannot hold a credential. A token with no part that can hold
// one is kept as written, the same rule SanitizeURLError follows for requested URLs.
func sanitizeURLToken(token string) string {
	raw := strings.TrimRight(token, `"'),.:;>]}!`)
	if !URLMayHoldCredential(raw) {
		return token
	}
	return SanitizeURL(raw) + token[len(raw):]
}
