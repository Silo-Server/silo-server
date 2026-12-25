package sections

import (
	"context"

	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore/pgstoretest"
)

// TestNextUpModeScopeForAnotherProfileIsNotUsed: the scope answers only for
// the profile it was resolved for.
func TestNextUpModeScopeForAnotherProfileIsNotUsed(t *testing.T) {
	store := pgstoretest.New(t, "profile-1")
	ctx := access.SetScope(context.Background(), access.Scope{
		UserID: 1, ProfileID: "profile-2", NextUpMode: NextUpModeSeparate,
	})
	if got := NextUpMode(ctx, store, nil, "profile-1"); got != NextUpModeCombined {
		t.Errorf("NextUpMode = %q, want profile-1's stored default %q", got, NextUpModeCombined)
	}
}
