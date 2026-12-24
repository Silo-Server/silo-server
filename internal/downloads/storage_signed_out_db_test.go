package downloads

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

// signIn opens a login session on the fixture's account from deviceID ("" for
// a client that names none) and returns a func that ends it.
func (f managedFixture) signIn(t *testing.T, deviceID string) (signOut func()) {
	t.Helper()
	id := uuid.NewString()
	if _, err := f.pool.Exec(t.Context(), `INSERT INTO auth_sessions (id, user_id, device_id, expires_at)
		VALUES ($1, $2, NULLIF($3, ''), now() + interval '30 days')`, id, f.userID, deviceID); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if _, err := f.pool.Exec(t.Context(), `UPDATE auth_sessions SET revoked_at = now() WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
	}
}

// signedOut reports what the device list says about device A, with and
// without the signed-out filter.
func (f managedFixture) signedOut(t *testing.T) bool {
	t.Helper()
	list := func(only bool) []AdminDeviceRow {
		rows, err := f.repo.listDevicesPage(t.Context(), AdminDeviceFilter{SignedOutOnly: only}, nil, adminPageMaxLimit)
		if err != nil {
			t.Fatal(err)
		}
		return slices.DeleteFunc(rows, func(r AdminDeviceRow) bool { return r.DeviceID != f.deviceA })
	}
	all, filtered := list(false), list(true)
	if len(all) != 1 || len(filtered) == 1 != all[0].SignedOut {
		t.Fatalf("device listed %d times, %d times as signed out; its row says signed out = %t", len(all), len(filtered), all[0].SignedOut)
	}
	return all[0].SignedOut
}

// A device counts as signed out only when nothing on its account can be it: a
// session from before sessions named their device might be.
func TestDeviceSignedOutStateDB(t *testing.T) {
	f := seedManagedFixture(t)
	if err := f.repo.Create(t.Context(), f.fenceDownload("signed-out-"+f.contentID, f.fileID, f.contentID, true)); err != nil {
		t.Fatal(err)
	}
	f.signIn(t, f.deviceB)
	if !f.signedOut(t) {
		t.Fatal("a device without a session is listed as signed in")
	}
	for name, deviceID := range map[string]string{"its own session": f.deviceA, "a session that names no device": ""} {
		signOut := f.signIn(t, deviceID)
		if f.signedOut(t) {
			t.Fatalf("listed as signed out despite %s", name)
		}
		signOut()
	}
	if !f.signedOut(t) {
		t.Fatal("a device whose sessions ended is listed as signed in")
	}

	app := seedGrantDevice(t)
	if err := app.repo.Create(t.Context(), app.fenceDownload("signed-out-app-"+app.contentID, app.fileID, app.contentID, true)); err != nil {
		t.Fatal(err)
	}
	if app.signedOut(t) {
		t.Fatal("an app whose key is enrolled is listed as signed out")
	}
}

// A signed-out device cannot confirm a revoke, so an administrator can remove
// its downloads outright, rows already waiting for it included. A signed-in
// device keeps the revoke it will act on.
func TestRemoveSignedOutDeviceDB(t *testing.T) {
	ctx := t.Context()
	f := seedManagedFixture(t)
	other := f.episodeFile(t, f.contentID+"-e1")
	waiting := f.fenceDownload("remove-waiting-"+f.contentID, f.fileID, f.contentID, true)
	episode := f.fenceDownload("remove-episode-"+f.contentID, other, f.contentID, true)
	episode.EpisodeID = f.contentID + "-e1"
	for _, d := range []*Download{waiting, episode} {
		if err := f.repo.Create(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.repo.RevokeManaged(ctx, RevokeRequest{IDs: []string{waiting.ID}}, newStorageBatchID()); err != nil {
		t.Fatal(err)
	}
	remove := RevokeRequest{UserID: f.userID, ProfileID: f.profileA, DeviceID: f.deviceA, Remove: true}

	signOut := f.signIn(t, f.deviceA)
	if _, err := f.repo.RevokeManaged(ctx, remove, newStorageBatchID()); !errors.Is(err, ErrDeviceSignedIn) {
		t.Fatalf("removing a signed-in device = %v, want ErrDeviceSignedIn", err)
	}
	if left, err := f.repo.ListManaged(ctx, f.userID, f.profileA, f.deviceA); err != nil || len(left) != 2 {
		t.Fatalf("a refused removal left %d downloads (%v), want 2", len(left), err)
	}
	signOut()

	result, err := f.repo.RevokeManaged(ctx, remove, newStorageBatchID())
	if err != nil || len(result.Revoked) != 1 || result.Removed != 2 {
		t.Fatalf("removal = %+v, %v; want 1 newly revoked and 2 removed", result, err)
	}
	if left, err := f.repo.ListManaged(ctx, f.userID, f.profileA, f.deviceA); err != nil || len(left) != 0 {
		t.Fatalf("removal left %d downloads (%v), want none", len(left), err)
	}
}

// The sweep takes only the unfinished downloads of a device that is signed out
// and unseen for the whole grace period. Without the finished ones, a device
// that signs in again downloads its monitored episodes a second time; without
// the revoked ones, it keeps copies an administrator took back.
func TestSweepRemovesUnfinishedDownloadsOfSignedOutDevicesDB(t *testing.T) {
	ctx := t.Context()
	f := seedManagedFixture(t)
	cutoff := time.Now().Add(-staleDeviceAge)
	ids := map[string]string{}
	for i, status := range []string{StatusReady, StatusCompleted, StatusRevoked} {
		d := f.fenceDownload("sweep-"+status+f.contentID, f.fileID, f.contentID, true)
		d.EpisodeID = fmt.Sprintf("%s-e%d", f.contentID, i)
		d.MediaFileID = f.episodeFile(t, d.EpisodeID)
		if err := f.repo.Create(ctx, d); err != nil {
			t.Fatal(err)
		}
		if _, err := f.pool.Exec(ctx, `UPDATE downloads SET status = $2, updated_at = $3 WHERE id = $1`, d.ID, status, cutoff.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		ids[d.ID] = status
	}
	seen := func(at time.Time) {
		t.Helper()
		if _, err := f.pool.Exec(ctx, `UPDATE user_devices SET last_seen_at = $2 WHERE user_id = $1`, f.userID, at); err != nil {
			t.Fatal(err)
		}
	}
	swept := func() (statuses []string) {
		t.Helper()
		removed, err := f.repo.RemoveUnfinishedOnSignedOutDevices(ctx, cutoff)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range removed {
			if status, ok := ids[d.ID]; ok {
				statuses = append(statuses, status)
			}
		}
		return statuses
	}
	seen(cutoff.Add(time.Hour))
	if got := swept(); len(got) != 0 {
		t.Fatalf("removed %v from a device seen within the grace period", got)
	}
	seen(cutoff.Add(-time.Hour))
	signOut := f.signIn(t, f.deviceA)
	if got := swept(); len(got) != 0 {
		t.Fatalf("removed %v from a signed-in device", got)
	}
	signOut()
	if got := swept(); !slices.Equal(got, []string{StatusReady}) {
		t.Fatalf("removed %v from a signed-out device, want only the unfinished download", got)
	}
}
