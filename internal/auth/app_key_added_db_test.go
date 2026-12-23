package auth

import (
	"context"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/auditmutation/audittest"
	"github.com/Silo-Server/silo-server/internal/clientip"
)

// addedCtx is the context of an audited v2 request on pattern, from the
// address audittest's request comes from, signed in as userID when set.
func (e *keyEnv) addedCtx(t *testing.T, pattern string, userID *int) context.Context {
	t.Helper()
	ctx, _ := audittest.Context(t, e.pool, audittest.Request{Method: http.MethodPost, Pattern: pattern, Path: pattern, UserID: userID, OptIn: true})
	if clientip.FromContext(ctx) == "" {
		t.Fatal("the request has no client address")
	}
	return ctx
}
