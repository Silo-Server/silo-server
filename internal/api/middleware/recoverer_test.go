package middleware

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// A listener whose paths carry another credential redacts it too, after the
// {token} and {secret} parameters.
func TestRecovererRedactingPathAppliesTheListenersRedaction(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	const token, play = "s3cr3t-stream-token", "s3cr3t-play-session"
	router := chi.NewRouter()
	router.Use(RecovererRedactingPath(func(path string) string { return strings.ReplaceAll(path, play, "[play]") }))
	router.Get("/stream/{token}/{play}", func(http.ResponseWriter, *http.Request) { panic("boom") })
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stream/"+token+"/"+play, nil))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if strings.Contains(logs.String(), token) || strings.Contains(logs.String(), play) || !strings.Contains(logs.String(), "/stream/[redacted]/[play]") {
		t.Fatalf("panic log = %q, want both credentials redacted", logs.String())
	}
}

// The panic value is logged with its credential assignments masked, nested
// ones included: an error from a plugin or gRPC call can carry one in its
// text (desc = api_key=...), and the log handler redacts by key only.
func TestRecovererRedactsSecretsInThePanicValue(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	const secret = "s3cr3t-api-key"
	handler := Recoverer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(errors.New("rpc error: code = Unknown desc = api_key=" + secret))
	}))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))

	if strings.Contains(logs.String(), secret) || !strings.Contains(logs.String(), "desc = api_key=[REDACTED]") {
		t.Fatalf("panic log = %q, want the panic value with its api_key masked", logs.String())
	}
}

// An aborted response is not a panic to answer: Recoverer passes
// http.ErrAbortHandler on, so net/http still breaks the connection.
func TestRecovererPassesAbortThrough(t *testing.T) {
	handler := Recoverer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	defer func() {
		if rec := recover(); rec != http.ErrAbortHandler { //nolint:errorlint // sentinel compared by identity, as net/http does
			t.Fatalf("recovered %v, want http.ErrAbortHandler", rec)
		}
	}()
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	t.Fatal("Recoverer swallowed http.ErrAbortHandler")
}

// A panic after the status went out can't be answered with a 500, so the
// connection is broken: returning would end the partial body as a complete
// response (#5240). Before that, the client gets a 500 without the length and
// freshness the handler set for its own body. A status code net/http rejects
// starts nothing: a plugin route can send one.
func TestRecovererNeverFinishesAPanickingHandlersResponse(t *testing.T) {
	for _, tc := range []struct {
		name    string
		respond func(http.ResponseWriter)
		started bool
	}{
		{name: "nothing sent", respond: func(http.ResponseWriter) {}},
		{name: "invalid status", respond: func(w http.ResponseWriter) { w.WriteHeader(42) }},
		{name: "partial body", respond: func(w http.ResponseWriter) { _, _ = w.Write([]byte("partial")) }, started: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			defer func() {
				panicked := recover()
				if tc.started {
					if panicked != http.ErrAbortHandler { //nolint:errorlint // sentinel compared by identity, as net/http does
						t.Fatalf("panic = %v, want http.ErrAbortHandler", panicked)
					}
					return
				}
				h := rec.Header()
				if panicked != nil || rec.Code != http.StatusInternalServerError || h.Get("Content-Length") != "" || h.Get("Cache-Control") != "" {
					t.Fatalf("status = %d, header = %v, panic = %v, want a 500 without the body's fields", rec.Code, h, panicked)
				}
			}()
			Recoverer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", "900")
				w.Header().Set("Cache-Control", "public, max-age=3600")
				tc.respond(w)
				panic("boom")
			})).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		})
	}
}
