package livetv_test

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/activitylog"
	"github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/livetv"
)

type recordedActivity struct{ entries []activitylog.LogEntry }

func (r *recordedActivity) Write(entry activitylog.LogEntry) { r.entries = append(r.entries, entry) }
func (r *recordedActivity) Close() error                     { return nil }

// TestNoLogSinkHoldsAGrant drives the request log, the panic log and the
// activity log with delivery paths: one that matches the route, one under
// the prefix that matches nothing, and spellings that reach the prefix only
// once the path is cleaned. None of the three writes the grant, as a path
// or as the pattern of a path that matched no route. The audit log takes
// its path from the same function, checked last.
func TestNoLogSinkHoldsAGrant(t *testing.T) {
	const grant = "gr4nt-0f-a-l1ve-sess10n"
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	activity := &recordedActivity{}
	router := chi.NewRouter()
	router.Use(middleware.RequestLogger("node"), activitylog.NewFilteredMiddleware(activity, "node", nil), middleware.Recoverer)
	router.Get(livetv.DeliveryPrefix+"{"+livetv.DeliveryToken+"}/"+livetv.MasterName, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusGone) })
	router.Get(livetv.DeliveryPrefix+"{"+livetv.DeliveryToken+"}/e/{epoch}/{segment}", func(http.ResponseWriter, *http.Request) { panic("boom") })

	paths := []string{
		livetv.DeliveryPrefix + grant + "/" + livetv.MasterName,
		livetv.DeliveryPrefix + grant + "/e/3/seg_000001.ts", // panics
		livetv.DeliveryPrefix + grant + "/nothing/here/at/all",
		livetv.DeliveryPrefix + grant,
		"/api/v2/tv//live/s/" + grant + "/" + livetv.MasterName,
		"/api/v2/x/../tv/live/s/" + grant + "/e/1/" + livetv.MediaName,
		// A grant shifted along by a segment in front, or sent where a
		// segment's name goes.
		livetv.DeliveryPrefix + "x/" + grant + "/" + livetv.MasterName,
		livetv.DeliveryPrefix + "x/e/1/" + grant + ".ts",
		// A grant that climbs out of the prefix by dot segments.
		livetv.DeliveryPrefix + "../" + grant + "/" + livetv.MasterName,
		livetv.DeliveryPrefix + grant + "/../../x",
		livetv.DeliveryPrefix + grant + "/..",
		// The same, encoded, once and twice, and with a backslash.
		livetv.DeliveryPrefix + "%2e%2e/" + grant + "/" + livetv.MasterName,
		livetv.DeliveryPrefix + grant + "%2F..%2F..%2Fx",
		livetv.DeliveryPrefix + grant + "/%252e%252e/%252e%252e/x",
		"/api/v2/tv/live%2Fs%2F" + grant + "/" + livetv.MasterName,
		"/api/v2/tv/live/s\\" + grant + "\\" + livetv.MasterName,
		"/API/v2/TV/live/S/" + grant + "/" + livetv.MasterName,
	}
	for _, path := range paths {
		req := httptest.NewRequest(http.MethodGet, "http://server.example.test/", nil)
		req.URL.Path = path
		router.ServeHTTP(httptest.NewRecorder(), req)
	}
	if strings.Contains(logs.String(), grant) {
		t.Errorf("the request or panic log holds the grant:\n%s", logs.String())
	}
	if n := strings.Count(logs.String(), "panic serving request"); n != 2 {
		t.Errorf("%d panics were logged, want the two requests that reach the segment route", n)
	}
	// A request under the prefix as the routes spell it writes no activity
	// row at all: a channel being watched is a fetch every few seconds, and
	// a flood of made-up grants would be a row a request. The spellings
	// that only read as the prefix are ordinary unknown paths and keep
	// their row, redacted.
	outside := 0
	for _, path := range paths {
		if !strings.HasPrefix(path, livetv.DeliveryPrefix) {
			outside++
		}
	}
	if len(activity.entries) != outside || outside == 0 {
		t.Errorf("the activity log recorded %d requests, want the %d that are not under the prefix as spelled", len(activity.entries), outside)
	}
	for _, entry := range activity.entries {
		if strings.HasPrefix(entry.Path, livetv.DeliveryPrefix) && !strings.HasPrefix(entry.Path, livetv.DeliveryPrefix+livetv.Redacted) {
			t.Errorf("the activity log has a delivery path that is not redacted: %q", entry.Path)
		}
	}
	for _, entry := range activity.entries {
		if strings.Contains(entry.Path, grant) || strings.Contains(entry.PathPattern, grant) {
			t.Errorf("the activity log holds the grant: path %q, pattern %q", entry.Path, entry.PathPattern)
		}
	}
	for _, path := range paths {
		if got := auditmutation.RedactSecretPath(nil, path); strings.Contains(got, grant) {
			t.Errorf("the audit log's path for %q holds the grant: %q", path, got)
		}
	}
	// A path that is not a delivery path is left exactly as it came.
	if got := auditmutation.RedactSecretPath(nil, "/api/v2//tv/channels"); got != "/api/v2//tv/channels" {
		t.Errorf("another path was rewritten: %q", got)
	}
}
