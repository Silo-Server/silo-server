package apiv2

import (
	"net/http"
	"testing"
)

func TestLoginRateLimited(t *testing.T) {
	deps := pilotDeps(nil, nil)
	var bucket string
	deps.BucketRateLimit = func(b string) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				bucket = b
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":"rate_limit_exceeded","message":"Too many requests."}`))
			})
		}
	}
	requireProblem(t, do(t, newTestHandler(t, deps), http.MethodPost, "/api/v2/auth/login", `{"username":"laura","password":"pw"}`, nil), TypeRateLimited)
	if bucket != "login" {
		t.Fatalf("bucket = %q", bucket)
	}
}
