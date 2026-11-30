package handlers

import (
	"context"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/collectionutil"
	"github.com/Silo-Server/silo-server/internal/mdblist"
)

type checkedMDBListLists struct{ err error }

func (c checkedMDBListLists) Check(context.Context, int, string) error { return c.err }

func (checkedMDBListLists) AccountLists(context.Context, int, string) ([]mdblist.AccountList, error) {
	return nil, nil
}

// The collection editor offers a profile its own MDBList lists when it can
// read them, and tells it to connect MDBList only when a connection is all
// that is missing: an old plugin or a rate-limited key is not fixed that way.
func TestProfileMDBListAccountListsState(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		lists       ProfileMDBListLists
		profile     string
		available   bool
		connectable bool
	}{
		"connected":           {lists: checkedMDBListLists{}, profile: "p1", available: true},
		"not connected":       {lists: checkedMDBListLists{err: collectionutil.ErrMDBListNoConnection}, profile: "p1", connectable: true},
		"plugin too old":      {lists: checkedMDBListLists{err: collectionutil.ErrMDBListProviderTooOld}, profile: "p1"},
		"rate limited":        {lists: checkedMDBListLists{err: &collectionutil.MDBListReadError{Kind: collectionutil.MDBListRateLimited}}, profile: "p1"},
		"no profile":          {lists: checkedMDBListLists{}, profile: ""},
		"no reader installed": {profile: "p1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := &UserCollectionImportHandler{ProfileMDBListLists: tc.lists}
			available, connectable := h.ProfileMDBListAccountListsState(context.Background(), 7, tc.profile)
			if available != tc.available || connectable != tc.connectable {
				t.Fatalf("state = (%t, %t), want (%t, %t)", available, connectable, tc.available, tc.connectable)
			}
		})
	}
}

// The profile's list picker answers configured=false only when the profile
// has nothing to read lists with; a failed read of its connection is an
// error, so the editor doesn't show a working profile as unconfigured.
func TestProfileMDBListAccountListsSeparatesUnconfiguredFromFailed(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		check   error
		wantErr bool
	}{
		"not connected":  {check: collectionutil.ErrMDBListNoConnection},
		"no plugin":      {check: collectionutil.ErrMDBListNoProvider},
		"plugin too old": {check: collectionutil.ErrMDBListProviderTooOld},
		"lookup failed":  {check: errors.New("connection read failed"), wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := &UserCollectionImportHandler{ProfileMDBListLists: checkedMDBListLists{err: tc.check}}
			view, err := h.ProfileMDBListAccountLists(context.Background(), 7, "p1")
			if (err != nil) != tc.wantErr || (!tc.wantErr && view.Configured) {
				t.Fatalf("view = %+v, err = %v; want error %t and configured=false otherwise", view, err, tc.wantErr)
			}
		})
	}
}
