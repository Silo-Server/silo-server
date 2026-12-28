package profileedits

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A waker that panics neither ends the process nor touches the response, and
// the request's other accounts are still woken. Regression: the wake runs
// outside the HTTP recoverer, so a panic there crashed the server.
func TestMiddlewareSurvivesAPanickingWaker(t *testing.T) {
	woken := make(chan int, 1)
	wake := Waker(func(_ context.Context, userID int) bool {
		if userID == 7 {
			panic("waker failed")
		}
		woken <- userID
		return true
	})
	handler := Middleware(wake)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		FromContext(r.Context()).noteAccount(7, 1)
		FromContext(r.Context()).noteAccount(8, 2)
		w.WriteHeader(http.StatusNoContent)
	}))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/profiles/p", nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("response status = %d, want %d", rec.Code, http.StatusNoContent)
	}
	select {
	case account := <-woken:
		if account != 8 {
			t.Fatalf("woke account %d, want 8", account)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the account after the panicking one was never woken")
	}
}
