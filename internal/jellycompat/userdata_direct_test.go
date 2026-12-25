package jellycompat

import (
	"context"
	"testing"

	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore/pgstoretest"
)

type compatTestUserStoreProvider struct {
	store userstore.UserStore
}

func (p compatTestUserStoreProvider) ForUser(context.Context, int) (userstore.UserStore, error) {
	return p.store, nil
}

func (p compatTestUserStoreProvider) Close() error {
	return nil
}

func newJellycompatUserStore(t *testing.T) userstore.UserStore {
	t.Helper()
	return pgstoretest.New(t, "profile-1")
}
