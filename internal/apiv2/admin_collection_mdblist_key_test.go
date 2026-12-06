package apiv2

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"

	catalogsvc "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// What a keyless sync stores for a private list (a failed run) and for a
// list whose public feed is empty (a warning run).
const (
	keylessPrivateMessage = "mdblist: This List is Private. To sync a private list, add an MDBList API key from the account that owns it in Settings › Providers"
	keylessEmptyMessage   = "MDBList's public feed lists nothing for this list. A list of episodes or seasons syncs only with an MDBList API key; add one in Settings › Providers"
)

type keylessAdminCollections struct {
	*fakeAdminCollections
	checked []string
}

func (f *keylessAdminCollections) CheckAdminMDBListLink(_ context.Context, link string) (bool, error) {
	f.checked = append(f.checked, link)
	if link == "https://example.com/x" {
		return false, fmt.Errorf("%w: wrong host", catalogsvc.ErrMDBListLinkInvalid)
	}
	return link == "https://mdblist.com/lists/alice/holiday-episodes", nil
}

func (f *keylessAdminCollections) SyncAdminCollection(context.Context, string) (*models.LibraryCollectionSyncRun, error) {
	return &models.LibraryCollectionSyncRun{ID: "run", CollectionID: "c1", Status: "warning", Message: keylessEmptyMessage, CreatedAt: fixedTime()}, nil
}

// An admin pasting an MDBList link learns whether the list syncs only with
// an MDBList API key, and a collection whose sync read nothing for want of
// that key says so as a reason code clients show in their own words.
func TestAdminCollectionsNameTheMissingMDBListKey(t *testing.T) {
	f := &keylessAdminCollections{fakeAdminCollections: newFakeAdminCollections()}
	f.view.LastSyncStatus = "failed"
	f.view.LastSyncMessage = keylessPrivateMessage
	deps, _ := libraryDeps(t)
	deps.AdminCollections = f
	h := newTestHandler(t, deps)

	var caps struct {
		MDBListLinkCheck bool `json:"mdblist_link_check"`
	}
	rec := do(t, h, http.MethodGet, "/api/v2/admin/collections/capabilities", "", bearer(adminToken))
	if err := json.Unmarshal(rec.Body.Bytes(), &caps); err != nil || !caps.MDBListLinkCheck {
		t.Fatalf("capabilities %d %s: want mdblist_link_check", rec.Code, rec.Body)
	}

	check := func(link string) (int, bool) {
		rec := do(t, h, http.MethodGet, "/api/v2/admin/collections/mdblist/link?url="+url.QueryEscape(link), "", bearer(adminToken))
		var body struct {
			NeedsAPIKey bool `json:"needs_api_key"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return rec.Code, body.NeedsAPIKey
	}
	if code, needs := check("https://mdblist.com/lists/alice/holiday-episodes"); code != 200 || !needs {
		t.Errorf("episode list = %d needs %v, want 200 needs true", code, needs)
	}
	if code, needs := check("https://mdblist.com/lists/alice/movies"); code != 200 || needs {
		t.Errorf("title list = %d needs %v, want 200 needs false", code, needs)
	}
	if code, _ := check("https://example.com/x"); code != http.StatusBadRequest {
		t.Errorf("other link = %d, want 400", code)
	}
	if rec := do(t, h, http.MethodGet, "/api/v2/admin/collections/mdblist/link?url="+url.QueryEscape("https://mdblist.com/lists/alice/movies"), "", bearer(memberToken)); rec.Code != http.StatusForbidden {
		t.Errorf("non-admin check = %d, want 403", rec.Code)
	}

	var collection struct {
		LastSyncReason  string `json:"last_sync_reason"`
		LastSyncMessage string `json:"last_sync_message"`
	}
	rec = do(t, h, http.MethodGet, "/api/v2/admin/collections/c1", "", bearer(adminToken))
	if err := json.Unmarshal(rec.Body.Bytes(), &collection); err != nil || collection.LastSyncReason != catalogsvc.SyncReasonMDBListAPIKeyRequired {
		t.Errorf("collection %d %s: want last_sync_reason %s", rec.Code, rec.Body, catalogsvc.SyncReasonMDBListAPIKeyRequired)
	}
	var run struct {
		Reason string `json:"reason"`
	}
	rec = do(t, h, http.MethodPost, "/api/v2/admin/collections/c1/sync", "", bearer(adminToken))
	if err := json.Unmarshal(rec.Body.Bytes(), &run); err != nil || run.Reason != catalogsvc.SyncReasonMDBListAPIKeyRequired {
		t.Errorf("sync %d %s: want reason %s", rec.Code, rec.Body, catalogsvc.SyncReasonMDBListAPIKeyRequired)
	}
}
