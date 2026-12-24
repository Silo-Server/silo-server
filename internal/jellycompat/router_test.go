package jellycompat

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

// A handler that panics while the compressor, or the image tag rewrite that
// image proxy clients get, still holds its JSON is answered with an empty 500,
// not with the partial body (#5240). Both must sit inside the recoverer.
func TestCompatPanicDropsHeldResponse(t *testing.T) {
	cfg, err := config.LoadFromDB(map[string]string{})
	if err != nil {
		t.Fatalf("LoadFromDB: %v", err)
	}
	router := NewRouter(Dependencies{
		Config: cfg, SessionStore: NewSessionStore(time.Hour, nil), IDCodec: NewResourceIDCodec(), SessionMgr: &testCompatSessionManager{},
	})
	router.Get("/panic-test", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"Items":[`))
		panic("boom")
	})
	for _, userAgent := range []string{"", "Infuse-Direct/8.0"} {
		req := httptest.NewRequest(http.MethodGet, "/panic-test", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		req.Header.Set("User-Agent", userAgent)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError || rec.Body.Len() != 0 {
			t.Errorf("User-Agent %q: status = %d with %d body bytes, want an empty 500", userAgent, rec.Code, rec.Body.Len())
		}
	}
}
