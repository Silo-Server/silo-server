package jellycompat

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
)

// A panic on an HLS route logs the path with the play session ID redacted, as
// the request logger does: the ID authorizes the play's media requests.
func TestCompatPanicLogRedactsTheHLSPlaySessionID(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	cfg, err := config.LoadFromDB(map[string]string{})
	if err != nil {
		t.Fatalf("LoadFromDB: %v", err)
	}
	const play = "s3cr3tplaysession"
	router := NewRouter(Dependencies{Config: cfg})
	router.Get("/Videos/{itemId}/hls/{playlistId}/zzpanic", func(http.ResponseWriter, *http.Request) { panic("boom") })

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/Videos/item/hls/"+play+"/zzpanic", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if !strings.Contains(logs.String(), "panic serving request") || strings.Contains(logs.String(), play) {
		t.Fatalf("panic log = %q, want it without the play session ID", logs.String())
	}
}
