package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/downloads"
)

type fakeSubscriptionSync struct {
	row                 *downloads.Subscription
	page                downloads.SubscriptionSyncPage
	after               *catalogpkg.EpisodePagePosition
	user, limit         int
	profile, device, id string
}

func (f *fakeSubscriptionSync) SyncSubscriptionPage(_ context.Context, user int, profile, device, id string, after *catalogpkg.EpisodePagePosition, limit int, _ catalogpkg.AccessFilter, check func(*downloads.Subscription) error) (downloads.SubscriptionSyncPage, error) {
	f.user = user
	f.profile = profile
	f.device = device
	f.id = id
	f.limit = limit
	f.after = after
	if err := check(f.row); err != nil {
		return downloads.SubscriptionSyncPage{}, err
	}
	return f.page, nil
}

// The first page of a sync can save the season of an initially empty series.
// If the validator the client started with stopped working then, every later
// page and retry would fail. An edit must still end it.
func TestDownloadSubscriptionSyncKeepsItsValidatorWhenTheSeasonIsSaved(t *testing.T) {
	row := syntheticDownloadSubscription()
	row.Mode, row.SeasonNumbers = downloads.SubModeLatestSeason, nil
	body, err := json.Marshal(map[string]string{"subscription_id": row.ID, "etag": downloadSubscriptionOf(row).ETag})
	if err != nil {
		t.Fatal(err)
	}
	deps := fixtureDeps()
	deps.DownloadSubscriptionSync = &fakeSubscriptionSync{row: row}
	h := newTestHandler(t, deps)
	sync := func() int {
		headers := with(with(bearer(memberToken), "X-Profile-Id", "p-owner"), "X-Silo-Device-Id", "device-one")
		return do(t, h, http.MethodPost, Prefix+"/downloads/subscriptions/sync", string(body), headers).Code
	}
	row.TargetSeason = new(8)
	if code := sync(); code != http.StatusOK {
		t.Fatalf("sync after the season was saved: %d", code)
	}
	row.UpdatedAt = row.UpdatedAt.Add(time.Microsecond)
	if code := sync(); code != http.StatusConflict {
		t.Fatalf("sync after an edit: %d", code)
	}
}
