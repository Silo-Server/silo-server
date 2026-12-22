package main

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
)

// busyDeleteAdmin is account administration whose delete finds the account's
// avatar lock held.
type busyDeleteAdmin struct{ absAccountAdministration }

func (busyDeleteAdmin) DeleteAdminAccount(context.Context, int, int64, int64) error {
	return &handlers.APIError{Status: http.StatusServiceUnavailable, Code: "service_unavailable", Message: "The server is busy; try again in a moment", RetryAfter: 30}
}

// A user delete that cannot take the account's avatar lock tells the
// Audiobookshelf client when to retry instead of failing with a 500.
func TestABSDeleteAccountRetryAfter(t *testing.T) {
	m := &absAccountManager{admin: busyDeleteAdmin{}}
	err := m.DeleteAccount(t.Context(), "1", "2")
	var retry abs.RetryLaterError
	if !errors.As(err, &retry) || retry.Seconds != 30 {
		t.Fatalf("DeleteAccount() = %v, want abs.RetryLaterError{Seconds: 30}", err)
	}
}
