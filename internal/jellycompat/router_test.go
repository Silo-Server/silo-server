package jellycompat

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
)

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
