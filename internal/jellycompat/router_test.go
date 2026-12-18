package jellycompat

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
)

func TestRouterRejectsArbitraryCompatWebDirectory(t *testing.T) {
	root := t.TempDir()
	arbitrary := t.TempDir()
	if err := os.WriteFile(filepath.Join(arbitrary, "index.html"), []byte("<!doctype html>secret"), 0o644); err != nil {
		t.Fatalf("write arbitrary index: %v", err)
	}
	cfg, err := config.LoadFromDB(map[string]string{
		"jellyfin_compat.enabled":         "true",
		"jellyfin_compat.web_install_dir": root,
		"jellyfin_compat.web_dir":         arbitrary,
		"jellyfin_compat.web_version":     "10.11.6",
	})
	if err != nil {
		t.Fatalf("LoadFromDB: %v", err)
	}
	router := NewRouter(Dependencies{Config: cfg})

	req := httptest.NewRequest(http.MethodGet, "/web/", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusNotFound)
	}
	if strings.Contains(rec.Body.String(), "secret") {
		t.Fatalf("arbitrary web_dir content was served: %q", rec.Body.String())
	}
}

// A Jellyfin-compatible handler that panics after writing part of a JSON
// body the compressor holds is answered with the recoverer's 500, not with
// the partial body as a finished response (#5240). The recoverer sits inside
// the compressor, so this drives the router NewRouter builds.
func TestCompatPanicDropsHeldCompressedResponse(t *testing.T) {
	cfg, err := config.LoadFromDB(map[string]string{})
	if err != nil {
		t.Fatalf("LoadFromDB: %v", err)
	}
	router := NewRouter(Dependencies{
		Config:       cfg,
		SessionStore: NewSessionStore(time.Hour, nil),
		IDCodec:      NewResourceIDCodec(),
		SessionMgr:   &testCompatSessionManager{},
	})
	partial := strings.Repeat(`{"Item":1},`, 30)
	router.Get("/silopanicheldtest", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.Itoa(2*len(partial)))
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, partial)
		panic("boom")
	})

	req := httptest.NewRequest(http.MethodGet, "/silopanicheldtest", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want the recoverer's 500", rec.Code)
	}
	if coding, length := rec.Header().Get("Content-Encoding"), rec.Header().Get("Content-Length"); coding != "" || length != "" {
		t.Fatalf("500 carries the held response's Content-Encoding %q and Content-Length %q", coding, length)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("%d bytes of the held body were sent", rec.Body.Len())
	}
}
