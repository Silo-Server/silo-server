package handlers

import (
	"context"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// peerNameUsers answers every account read with one user.
type peerNameUsers struct{ UserRepository }

func (peerNameUsers) GetByID(_ context.Context, id int) (*models.User, error) {
	return &models.User{ID: id, Username: "alice"}, nil
}

// unreadableUserStores cannot open any account's store, as a SQLite account
// database that fails to open.
type unreadableUserStores struct{ userstore.UserStoreProvider }

func (unreadableUserStores) ForUser(context.Context, int) (userstore.UserStore, error) {
	return nil, errors.New("user store unavailable")
}

// On the per-account read, an account that was read but whose devices cannot be
// read keeps its username in the result, as the peer list showed it before the
// batched read: only the device names are missing.
func TestPeerNamesKeepTheUsernameWhenTheDeviceReadFails(t *testing.T) {
	h := &AdminHandler{userRepo: peerNameUsers{}, storeProv: unreadableUserStores{}}

	names, err := h.ReadAdminPeerNames(t.Context(), []int{7})

	if err != nil {
		t.Fatalf("ReadAdminPeerNames = %v, want the accounts that were read", err)
	}
	got, ok := names[7]
	if !ok || got.Username != "alice" {
		t.Fatalf("names for the account whose devices cannot be read = %+v, present %t; want username alice", got, ok)
	}
	if len(got.DeviceNames) != 0 {
		t.Fatalf("device names = %v, want none", got.DeviceNames)
	}
}
