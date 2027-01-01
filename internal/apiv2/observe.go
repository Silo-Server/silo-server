package apiv2

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/Silo-Server/silo-server/internal/activitylog"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/database/queryattr"
	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/telemetry"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// Observability for the v2 listener. Every v2 request is counted and logged
// once, here, and timed unless its operation is untimed (metaUntimed), with
// labels that are stable across releases and bounded in cardinality: the
// operation ID (never the raw path), the method folded into the fixed standard
// set, the status class, the problem type identifier, the credential class, and
// a fixed client family. The listener-wide request logger and metrics
// middleware skip the /api/v2/ subtree so a v2 request is not recorded twice
// with two label vocabularies.
//
// Nothing here logs a URL, a query string, a header value other than the
// clamped client identity, or a body. The request ID is the correlation
// handle: it is the same value in the X-Request-ID header, the Problem
// Details `instance`, and the request log line.

// Metric label names; the log attributes use the same spelling.
const (
	labelAPIMajor    = "api_major"
	labelOperationID = "operation_id"
	labelMethod      = "method"
	labelStatusClass = "status_class"
	labelErrorCode   = "error_code"
	labelAuthClass   = "auth_class"
	labelClient      = "client"
)

// Metric label values that are not derived from the request.
const (
	// labelNone is the operation_id, error_code or client label when the
	// request produced none (an unmatched path, a success, a nameless client).
	labelNone = "none"
	// authClassPublic labels a public operation, which runs no credential gate.
	authClassPublic = "public"
	// authClassAnonymous labels a gated operation that established no identity
	// (no credential, or one the gate refused).
	authClassAnonymous = "anonymous"
	// labelOther replaces methods outside the standard set and unknown
	// credential kinds. Client names fold through telemetry.ClientLabel.
	labelOther = "other"
	// maxClientNameLen and maxClientVersionLen clamp the X-Silo-Client and
	// X-Silo-Client-Version values before they reach a label or a log line.
	maxClientNameLen    = 64
	maxClientVersionLen = 32
)

var (
	requestInFlight = promauto.NewGaugeVec(prometheus.GaugeOpts{Name: "silo_apiv2_in_flight", Help: "Active native API v2 operations, including response streaming."}, []string{labelOperationID})
	requestsTotal   = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "streamapp_apiv2_requests_total",
		Help: "Native API v2 requests by operation, status class, problem type, credential class and client.",
	}, []string{labelAPIMajor, labelOperationID, labelMethod, labelStatusClass, labelErrorCode, labelAuthClass, labelClient})

	requestDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "streamapp_apiv2_request_duration_seconds",
		Help:    "Native API v2 request duration in seconds by operation. Media, file download, long poll and WebSocket operations are counted but not timed.",
		Buckets: prometheus.DefBuckets,
	}, []string{labelAPIMajor, labelOperationID, labelMethod})

	validationFailures = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "streamapp_apiv2_validation_failures_total",
		Help: "Native API v2 requests answered with the validation_failed problem, by operation.",
	}, []string{labelOperationID})

	// v1TombstoneRequests counts requests answered by the v1 retirement
	// tombstone (RecordV1Tombstone), so operators can see which clients still
	// call /api/v1.
	v1TombstoneRequests = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "streamapp_apiv1_tombstone_requests_total",
		Help: "Requests answered by the API v1 retirement tombstone, by method.",
	}, []string{labelMethod})
)

// RecordV1Tombstone counts one request answered by the v1 tombstone. The
// method label is bounded the same way as the v2 request vectors, so an
// unauthenticated caller cannot mint a series per invented method token.
func RecordV1Tombstone(method string) { v1TombstoneRequests.WithLabelValues(methodLabel(method)).Inc() }

// observation is the per-request record the middleware chain fills in as the
// request moves through the router, and the observe middleware reports once
// the response is written.
type observation struct {
	db          *queryattr.Request
	operationID string
	pathPattern string
	errorCode   string
	authClass   string
	// quiet writes the access line at debug level (RawOperation.QuietLog).
	quiet  bool
	userID *int
	// playbackSessionID correlates request logs only. It is never a metric label.
	playbackSessionID string
	// untimed keeps the request out of requestDuration (metaUntimed).
	untimed bool
	// clientNamedByGate marks a request whose client name the origin gate set
	// (a session another app's key opened); only then is the reserved name
	// logged.
	clientNamedByGate bool
}

type observationKey struct{}

func observationFrom(ctx context.Context) *observation {
	o, _ := ctx.Value(observationKey{}).(*observation)
	return o
}

// unquiet keeps the access line of a RawOperation.QuietLog request at info
// level. It does nothing on a listener that keeps no observation.
func unquiet(r *http.Request) {
	if o := observationFrom(r.Context()); o != nil {
		o.quiet = false
	}
}

// observe is the outermost v2 chi middleware after requestID: it records the
// request once, whatever answered it (an operation, a gate, the 404/405
// fallbacks, the panic recovery inside bufferResponse, or recoverRaw for a
// panic that reached no Huma operation).
func observe(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ctx, span := otel.Tracer("silo/apiv2").Start(telemetry.PublicContext(r.Context()), "api.v2.unmatched", trace.WithNewRoot(), trace.WithSpanKind(trace.SpanKindServer))
		if span.IsRecording() {
			span.SetAttributes(attribute.String("http.request.method", methodLabel(r.Method)))
		}
		defer span.End()
		ctx, db := queryattr.StartRequest(ctx)
		r = r.WithContext(ctx)
		o := &observation{db: db, operationID: labelNone, errorCode: labelNone, authClass: authClassAnonymous}
		r = r.WithContext(context.WithValue(r.Context(), observationKey{}, o))
		sw := &statusRecorder{ResponseWriter: w}
		httpstream.Serve(recoverRaw(next, sw), sw, r, func(aborted bool) {
			status := sw.status
			if activitylog.RecordedStatus(r, status, status != 0) == activitylog.StatusClientClosedRequest {
				// The client went away, and its server error is recorded as
				// abandoned, as the activity log records it as 499. The error is
				// still written: net/http also cancels the context of a client
				// that only half-closed, and an unwritten response would reach
				// that client as an empty 200.
				status = 0
			}
			if span.IsRecording() {
				span.SetAttributes(attribute.String("operation", o.operationID), attribute.String("error.type", o.errorCode))
				if status != 0 {
					span.SetAttributes(attribute.Int("http.response.status_code", status))
				}
				switch {
				case aborted:
					span.SetAttributes(attribute.String("http.response.outcome", "aborted"))
					span.SetStatus(codes.Error, "aborted")
				case status == 0 && sw.hijacked:
					span.SetAttributes(attribute.String("http.response.outcome", "hijacked"))
				case status == 0:
					span.SetAttributes(attribute.String("http.response.outcome", "abandoned"))
				case status >= 500:
					span.SetStatus(codes.Error, "server_error")
				}
			}
			if o.quiet && sw.cutShort(r) {
				o.quiet = false
			}
			report(r, o, status, aborted, sw.hijacked, sw.bytes, time.Since(start))
		})
	})
}

// recoverRaw answers a panic that bufferResponse did not catch: one from a raw
// registration or from a v2 chi middleware. Without it the panic would unwind
// past observe unrecorded, to the listener-wide recoverer, whose empty 500
// differs from the internal_error problem every Huma operation answers with.
// A response that is already committed cannot be replaced, so it is broken
// with http.ErrAbortHandler and recorded as aborted, as a handler that aborts
// itself is. A hijacked connection is recorded the same way, but it belongs to
// the handler: net/http does not close it, so the handler's own cleanup must.
// That sentinel passes through untouched.
func recoverRaw(next http.Handler, sw *statusRecorder) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			rec := recover()
			if rec == nil {
				return
			}
			if rec == http.ErrAbortHandler { //nolint:errorlint // sentinel compared by identity, as net/http does
				panic(rec)
			}
			logHandlerPanic(r, rec)
			if sw.status != 0 || sw.hijacked {
				panic(http.ErrAbortHandler)
			}
			// Drop the headers that describe the handler's unsent body. The
			// rest stay: the listener's and the route's (request ID, nosniff,
			// media CORS), so a cross-origin player can still read the problem.
			h := w.Header()
			for _, name := range rawRepresentationHeaders {
				h.Del(name)
			}
			writeProblem(w, r, NewProblem(TypeInternalError, "An unexpected error occurred."))
		}()
		next.ServeHTTP(w, r)
	})
}

// rawRepresentationHeaders describe a raw handler's own body. writeProblem
// replaces Content-Type and Cache-Control itself.
//
//nolint:goconst // plain header names; the package's constants are named for other features
var rawRepresentationHeaders = []string{
	"Accept-Ranges", "Content-Disposition", "Content-Encoding", "Content-Language",
	"Content-Length", "Content-Range", "Content-Security-Policy", "ETag",
	"Last-Modified", "Location", "Trailer",
}

// logHandlerPanic logs a recovered v2 handler panic with its stack. The panic
// value is free text that may quote a credential, so it is masked first.
func logHandlerPanic(r *http.Request, rec any) {
	slog.ErrorContext(r.Context(), "apiv2 handler panic",
		"component", "apiv2",
		"request_id", requestIDFrom(r.Context()),
		"panic", logredact.SanitizeText(fmt.Sprint(rec)),
		"stack", string(debug.Stack()))
}

// statusRecorder captures structured and raw response statuses and counts the
// body bytes the handler wrote, before any compression (the compression
// middleware wraps the v2 router from outside). Unwrap lets
// http.ResponseController reach streaming capabilities on the original writer.
type statusRecorder struct {
	http.ResponseWriter
	status   int
	hijacked bool
	bytes    int64
}

// WriteHeader records the first final status the writer below accepted. An
// informational 1xx (other than 101) commits nothing, and net/http panics on an
// invalid code before sending any header; neither may make a panic that
// follows look like it broke a committed response.
func (s *statusRecorder) WriteHeader(status int) {
	s.ResponseWriter.WriteHeader(status)
	if s.status == 0 && (status >= 200 || status == http.StatusSwitchingProtocols) {
		s.status = status
	}
}

func (s *statusRecorder) Write(p []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	n, err := s.ResponseWriter.Write(p)
	s.bytes += int64(n)
	return n, err
}

// ReadFrom keeps the zero-copy path for media responses. io.Copy finds
// io.ReaderFrom only by direct assertion, and chi's response wrapper offers it
// only when the writer it wraps does, so without this a managed download file
// is copied through a 32 KB buffer instead of sendfile.
func (s *statusRecorder) ReadFrom(src io.Reader) (int64, error) {
	// Bytes that fall back to Write are counted there.
	return httpstream.ForwardReadFrom(s.ResponseWriter, s, src, 0, func(n int64, _ error) {
		// net/http commits the header only once the source yields bytes, so
		// a handler whose copy failed at once can still send an error status.
		if n > 0 && s.status == 0 {
			s.status = http.StatusOK
		}
		s.bytes += n
	})
}

// cutShort reports a body that ended before its declared length on a request
// that is still live: its source failed after the status was sent, which
// nothing else records. It is a best effort. net/http cancels the request of
// a client that left, over HTTP/2 sometimes too late to tell the two apart,
// and it cancels one that ran into the write timeout as well.
func (s *statusRecorder) cutShort(r *http.Request) bool {
	if r.Method == http.MethodHead || r.Context().Err() != nil {
		return false
	}
	declared, err := strconv.ParseInt(s.Header().Get("Content-Length"), 10, 64)
	return err == nil && s.bytes < declared
}

// FlushError commits the headers like the writer it wraps would, and passes
// that writer's flush error to http.ResponseController callers.
func (s *statusRecorder) FlushError() error {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return http.NewResponseController(s.ResponseWriter).Flush()
}

// Flush serves http.Flusher callers, chi's wrapper among them: it offers
// ReadFrom only when the writer it wraps can also flush.
func (s *statusRecorder) Flush() { _ = s.FlushError() }

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// Hijack preserves the legacy http.Hijacker interface used by Gorilla's
// WebSocket upgrader. ResponseController also traverses Unwrap-only writers.
// A hijack alone does not prove which bytes the handler sent on the connection,
// so it must not fabricate an observed HTTP status.
func (s *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(s.ResponseWriter).Hijack()
	if err == nil {
		s.hijacked = true
	}
	return conn, rw, err
}

func report(r *http.Request, o *observation, status int, aborted, hijacked bool, bodyBytes int64, elapsed time.Duration) {
	// Read when the line is written, not when the request arrives: the origin
	// gate names the client of a session another app's key opened, and drops
	// that name from every other caller, on the request's shared headers.
	name, version := clientIdentity(r, o.clientNamedByGate)
	major := strconv.Itoa(APIMajor)
	method := methodLabel(r.Method)
	class := statusClass(status)
	switch {
	case aborted:
		// The handler broke the response after sending its status.
		class = "aborted"
	case status == 0 && hijacked:
		class = "hijacked"
	}
	requestsTotal.WithLabelValues(major, o.operationID, method, class, o.errorCode, o.authClass, telemetry.ClientLabel(name)).Inc()
	if !o.untimed {
		requestDuration.WithLabelValues(major, o.operationID, method).Observe(elapsed.Seconds())
	}
	if o.errorCode == TypeValidationFailed.ID {
		validationFailures.WithLabelValues(o.operationID).Inc()
	}

	attrs := []any{
		"component", "apiv2",
		"request_id", requestIDFrom(r.Context()),
		labelAPIMajor, APIMajor,
		labelOperationID, o.operationID,
		labelMethod, method,
		"path_pattern", o.pathPattern,
		"status", status,
		labelStatusClass, class,
		labelErrorCode, o.errorCode,
		labelAuthClass, o.authClass,
		"duration_ms", elapsed.Milliseconds(),
		"body_bytes", bodyBytes,
		"client_ip", clientip.FromContext(r.Context()),
	}
	if name != "" {
		attrs = append(attrs, "client_name", name)
	}
	if version != "" {
		attrs = append(attrs, "client_version", version)
	}
	if build := clampLabel(r.Header.Get("X-Silo-Client-Build"), maxClientVersionLen); build != "" {
		attrs = append(attrs, "client_build", build)
	}
	if o.userID != nil {
		attrs = append(attrs, "user_id", *o.userID)
	}
	if o.playbackSessionID != "" {
		attrs = append(attrs, "playback_session_id", o.playbackSessionID)
	}
	attrs = append(attrs, o.db.LogAttrs()...)
	level := slog.LevelInfo
	if o.quiet && status != http.StatusTooManyRequests && (status < http.StatusInternalServerError || status == http.StatusServiceUnavailable) {
		level = slog.LevelDebug
	}
	slog.Log(r.Context(), level, "apiv2 request", attrs...)
}

// methodLabel folds the request method into a bounded label. The observe
// middleware runs ahead of routing, so it also records the 404 and 405
// fallbacks, and chi routes any syntactically valid method token to the
// latter: an unauthenticated caller could otherwise mint a fresh series per
// invented method. Only the standard methods keep their name; the rest are
// labelOther, in the metric and in the log line alike.
func methodLabel(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions:
		return method
	}
	return labelOther
}

// statusClass buckets a status for the metric label. A response that was
// never written, or a server error whose client went away, is "abandoned"
// rather than a fabricated code.
func statusClass(status int) string {
	if status == 0 {
		return "abandoned"
	}
	return strconv.Itoa(status/100) + "xx"
}

// clientIdentity reads the client's self-reported name and version, clamped
// to a printable bounded string. The values are opaque: trimmed, length
// limited, control characters dropped, never parsed or validated. The
// reserved client name is logged only for a request the origin gate named
// (namedByGate); any other request whose logged name is the reserved name is
// logged with none, whether it never reached the gate (a public operation, a
// refused credential, an unknown route) or the log's shorter cut left only
// the reserved name.
func clientIdentity(r *http.Request, namedByGate bool) (name, version string) {
	name = clampLabel(r.Header.Get("X-Silo-Client"), maxClientNameLen)
	switch {
	case namedByGate:
		name = playback.GrantedAppClientName
	case playback.IsGrantedAppClientName(name):
		name = ""
	}
	return name, clampLabel(r.Header.Get("X-Silo-Client-Version"), maxClientVersionLen)
}

func clampLabel(v string, limit int) string {
	v = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, strings.TrimSpace(v))
	if len(v) > limit {
		v = v[:limit]
	}
	return v
}

// observeOperation is the first Huma middleware: the request matched an
// operation, so the record names it. Nothing after this point can change
// which operation answered.
func observeOperation(ctx huma.Context, next func(huma.Context)) {
	opID := ctx.Operation().OperationID
	trace.SpanFromContext(ctx.Context()).SetName("api.v2." + opID)
	active := requestInFlight.WithLabelValues(opID)
	active.Inc()
	defer active.Dec()
	if o := observationFrom(ctx.Context()); o != nil {
		op := ctx.Operation()
		o.operationID = op.OperationID
		o.pathPattern = op.Path
		o.untimed, _ = op.Metadata[metaUntimed].(bool)
		if class, _ := op.Metadata[metaClass].(Class); class == ClassPublic {
			o.authClass = authClassPublic
		}
		o.quiet, _ = op.Metadata[metaQuietLog].(bool)
	}
	next(ctx)
}

// observeIdentity runs after classGate admitted the request: the credential
// class and the account come from the claims the auth gate stored.
func observeIdentity(ctx huma.Context, next func(huma.Context)) {
	if o := observationFrom(ctx.Context()); o != nil {
		if claims := apimw.GetClaims(ctx.Context()); claims != nil {
			o.authClass = authClassFor(claims)
			id := claims.UserID
			o.userID = &id
		}
	}
	next(ctx)
}

// authClassFor names the credential kind without echoing anything from it.
func authClassFor(claims *auth.Claims) string {
	switch claims.TokenType {
	case auth.TokenTypeAPIKey:
		return "api_key"
	case auth.TokenTypePluginAccess:
		return "plugin"
	case auth.TokenTypeAccess:
		return "session"
	default:
		return labelOther
	}
}

// notePlaybackSession records the path ID after the service has verified
// ownership. A terminal replan can omit the session ID from its response.
func notePlaybackSession(ctx context.Context, sessionID ID) {
	if lc := activitylog.GetPlaybackLogContext(ctx); lc != nil {
		lc.PlaybackSessionID = string(sessionID)
	}
	if o := observationFrom(ctx); o != nil {
		o.playbackSessionID = string(sessionID)
	}
}

// noteProblem records the problem type identifier for the metric and log
// labels. The identifier is the catalog's, never client input.
func noteProblem(ctx context.Context, p *Problem) {
	if o := observationFrom(ctx); o != nil && p != nil {
		o.errorCode = strings.TrimPrefix(p.Type, ProblemTypeOrigin)
	}
}
