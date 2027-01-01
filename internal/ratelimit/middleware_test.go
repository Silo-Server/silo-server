package ratelimit

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/clientip"
)

type recordingLimiter struct {
	keys   []string
	rates  []Rate
	denied map[string]bool
}

func (l *recordingLimiter) Allow(_ context.Context, key string, limit Rate) AllowResult {
	l.keys = append(l.keys, key)
	l.rates = append(l.rates, limit)
	return AllowResult{
		Allowed:   !l.denied[key],
		Limit:     max(1, int(limit.RequestsPerSecond)),
		Remaining: 1,
		ResetAt:   time.Now().Add(time.Second),
	}
}

func (*recordingLimiter) Close() {}

// A client over its own per-IP limit must not drain the shared global budget:
// with a two-request global burst and a one-request per-IP burst, client A's
// rejected retries used to spend the global tokens and get client B rejected.
func TestHandlerRejectedClientDoesNotDrainGlobalBudget(t *testing.T) {
	perKey := NewMemoryLimiter()
	t.Cleanup(perKey.Close)
	global := NewMemoryLimiter()
	t.Cleanup(global.Close)
	mw := NewMiddleware(perKey, global, nil, true)
	cfg := DefaultConfig()
	cfg.GlobalReqPerSecond = 2 // burst of 2, refills one token every 500ms
	cfg.IPReqPerSecond = 0.001
	cfg.IPReqPerMinute = 0.06
	cfg.IPBurst = 1
	mw.cfg = cfg

	served := map[string]int{}
	handler := mw.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served[clientip.FromContext(r.Context())]++
		w.WriteHeader(http.StatusNoContent)
	}))
	send := func(ip string) int {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/items", nil)
		req = req.WithContext(clientip.SetContext(req.Context(), ip))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}

	const clientA, clientB = "203.0.113.10", "203.0.113.20"
	if code := send(clientA); code != http.StatusNoContent {
		t.Fatalf("client A first request = %d, want 204", code)
	}
	for i := range 5 {
		if code := send(clientA); code != http.StatusTooManyRequests {
			t.Fatalf("client A retry %d = %d, want 429", i, code)
		}
	}
	if code := send(clientB); code != http.StatusNoContent {
		t.Fatalf("client B = %d, want 204: client A's rejected requests drained the global budget", code)
	}
	if served[clientA] != 1 || served[clientB] != 1 {
		t.Fatalf("served = %#v, want one request each", served)
	}
}
