package middleware

import (
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"

	chimw "github.com/go-chi/chi/v5/middleware"

	"github.com/Silo-Server/silo-server/internal/activitylog"
	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/logredact"
)

// Recoverer answers a handler's panic with a 500 that the recording
// middleware around it sees, so the request metrics and the activity log
// record the crash like any other server error (#3735). Unlike chi's
// Recoverer it writes the 500 for an upgrade request too: chi skips the write
// when the request asks for Connection: Upgrade, and the recorders would then
// keep their default 200. The 500 drops the header fields that described the
// handler's body. A handler that already sent its status can't be answered, so
// the connection is broken with http.ErrAbortHandler: returning would end the
// partial body as a complete one (#5240). http.ErrAbortHandler itself passes
// through unchanged.
func Recoverer(next http.Handler) http.Handler {
	return RecovererRedactingPath(nil)(next)
}

// RecovererRedactingPath is Recoverer for a listener whose paths carry a
// credential that is not a {token} or {secret} parameter, such as the play
// session ID in a Jellyfin HLS path. redact, when set, is applied to the
// logged path after those parameters are redacted.
func RecovererRedactingPath(redact func(path string) string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return recoverer(next, redact)
	}
}

func recoverer(next http.Handler, redact func(path string) string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ww := &statusWriter{ResponseWriter: w}
		defer func() {
			rec := recover()
			if rec == nil {
				return
			}
			if rec == http.ErrAbortHandler { //nolint:errorlint // sentinel compared by identity, as net/http does
				panic(rec)
			}
			// The path can carry a bearer credential ({token} or {secret});
			// log it redacted, as the request and activity logs do. The panic
			// value can too, as an error's text (desc = api_key=...), and the
			// log handler redacts by key only, so it is masked here.
			path := activitylog.RedactSecretPathParams(r, r.URL.Path)
			if redact != nil {
				path = redact(path)
			}
			slog.ErrorContext(r.Context(), "panic serving request", "component", "api",
				"request_id", chimw.GetReqID(r.Context()), "method", r.Method,
				"path", path,
				"panic", logredact.SanitizeText(fmt.Sprint(rec)), "stack", string(debug.Stack()))
			if ww.written {
				panic(http.ErrAbortHandler)
			}
			httpstream.DropBodyFields(ww.Header())
			ww.WriteHeader(http.StatusInternalServerError)
		}()
		next.ServeHTTP(ww, r)
	})
}
