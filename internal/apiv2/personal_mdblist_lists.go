package apiv2

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/mdblist"
)

// The personal collection side of the profile's own MDBList lists: the
// mdblist_account_lists capabilities and listMyMDBListLists. The lists are
// read with the acting profile's MDBList watch provider connection.

type profileMDBListAccountLists interface {
	ProfileMDBListAccountListsState(ctx context.Context, userID int, profileID string) (available, connectable bool)
	ProfileMDBListAccountLists(ctx context.Context, userID int, profileID string) (handlers.MDBListAccountListsView, error)
}

// profileMDBListAccountListsState reports mdblist_account_lists and
// mdblist_account_lists_connectable for the acting profile.
func (reg *Registry) profileMDBListAccountListsState(ctx context.Context) (available, connectable bool) {
	svc, ok := reg.deps.CollectionImports.(profileMDBListAccountLists)
	if !ok {
		return false, false
	}
	userID, p := actingUserID(ctx)
	if p != nil {
		return false, false
	}
	return svc.ProfileMDBListAccountListsState(ctx, userID, profileFrom(ctx))
}

func (reg *Registry) listMyMDBListLists(ctx context.Context, _ *struct{}) (*MDBListAccountListCollectionOutput, error) {
	userID, p := actingUserID(ctx)
	if p != nil {
		return nil, p
	}
	return reg.profileMDBListLists(ctx, userID, profileFrom(ctx))
}

// profileMDBListLists lists the lists of profile profileID's own MDBList
// account on account userID, read with that profile's MDBList connection.
func (reg *Registry) profileMDBListLists(ctx context.Context, userID int, profileID string) (*MDBListAccountListCollectionOutput, error) {
	svc, ok := reg.deps.CollectionImports.(profileMDBListAccountLists)
	if !ok {
		return mdblistAccountListsOf(handlers.MDBListAccountListsView{Lists: []mdblist.AccountList{}}), nil
	}
	view, err := svc.ProfileMDBListAccountLists(ctx, userID, profileID)
	if err != nil {
		return nil, collectionProblem(err)
	}
	return mdblistAccountListsOf(view), nil
}
