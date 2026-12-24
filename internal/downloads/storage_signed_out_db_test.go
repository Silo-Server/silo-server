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
// a client that names none), opened by openedVia ("" for one older than that
// record), and returns a func that ends it.
func (f managedFixture) signIn(t *testing.T, deviceID, openedVia string) (signOut func()) {
	t.Helper()
	id := uuid.NewString()
	if _, err := f.pool.Exec(t.Context(), `INSERT INTO auth_sessions (id, user_id, device_id, opened_via, expires_at)
		VALUES ($1, $2, NULLIF($3, ''), NULLIF($4, ''), now() + interval '30 days')`, id, f.userID, deviceID, openedVia); err != nil {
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

// A device counts as signed out unless something on its account can be it: its
// own session or app key, or a session too old to say which device it is. A
// Jellyfin sign-in names no device either, and must not keep them all signed in.
func TestDeviceSignedOutStateDB(t *testing.T) {
	f := seedManagedFixture(t)
	if err := f.repo.Create(t.Context(), f.fenceDownload("signed-out-"+f.contentID, f.fileID, f.contentID, true)); err != nil {
		t.Fatal(err)
	}
	f.signIn(t, f.deviceB, "password")
	f.signIn(t, "", "password")
	if !f.signedOut(t) {
		t.Fatal("a device without a session is listed as signed in")
	}
	for name, s := range map[string]struct{ device, openedVia string }{
		"its own session":                     {f.deviceA, "password"},
		"an old session that names no device": {"", ""},
	} {
		signOut := f.signIn(t, s.device, s.openedVia)
		if f.signedOut(t) {
			t.Fatalf("listed as signed out despite %s", name)
		}
		signOut()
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

	signOut := f.signIn(t, f.deviceA, "password")
	if _, err := f.repo.RevokeManaged(ctx, remove, newStorageBatchID()); !errors.Is(err, ErrDeviceSignedIn) {
		t.Fatalf("removing a signed-in device = %v, want ErrDeviceSignedIn", err)
	}
	if left, err := f.repo.ListManaged(ctx, f.userID, f.profileA, f.deviceA); err != nil || len(left) != 2 {
		t.Fatalf("a refused removal left %d downloads (%v), want 2", len(left), err)
	}
	signOut()

	result, err := f.repo.RevokeManaged(ctx, remove, newStorageBatchID())
	if err != nil || len(result.Revoked) != 1 {
		t.Fatalf("removal = %+v, %v; want 1 newly revoked", result, err)
	}
	if left, err := f.repo.ListManaged(ctx, f.userID, f.profileA, f.deviceA); err != nil || len(left) != 0 {
		t.Fatalf("removal left %d downloads (%v), want none", len(left), err)
	}
}

// A sign-in that is still committing when an administrator removes the device
// wins: its session is seen, and the downloads stay.
func TestRemoveWaitsForSignInDB(t *testing.T) {
	ctx := t.Context()
	f := seedManagedFixture(t)
	if err := f.repo.Create(ctx, f.fenceDownload("remove-race-"+f.contentID, f.fileID, f.contentID, true)); err != nil {
		t.Fatal(err)
	}
	signIn, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = signIn.Rollback(ctx) }()
	if _, err := signIn.Exec(ctx, `INSERT INTO auth_sessions (id, user_id, device_id, expires_at)
		VALUES ($1, $2, $3, now() + interval '30 days')`, uuid.NewString(), f.userID, f.deviceA); err != nil {
		t.Fatal(err)
	}
	removed := make(chan error, 1)
	go func() {
		_, err := f.repo.RevokeManaged(ctx, RevokeRequest{UserID: f.userID, ProfileID: f.profileA, DeviceID: f.deviceA, Remove: true}, newStorageBatchID())
		removed <- err
	}()
	select {
	case err := <-removed:
		t.Fatalf("removal did not wait for the sign-in: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := signIn.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-removed; !errors.Is(err, ErrDeviceSignedIn) {
		t.Fatalf("removal after the sign-in = %v, want ErrDeviceSignedIn", err)
	}
}

// The sweep stops only unfinished prepared downloads, on a device that is
// signed out and unseen for the whole grace period. A finished or revoked row
// it changed would make a returning device download the file again, or keep a
// copy an administrator took back.
func TestSweepStopsUnfinishedDownloadsOfSignedOutDevicesDB(t *testing.T) {
	ctx := t.Context()
	f := seedManagedFixture(t)
	cutoff := time.Now().Add(-staleDeviceAge)
	artifact := f.contentID + "-artifact"
	if _, err := f.pool.Exec(ctx, `INSERT INTO download_artifacts (id, media_file_id, format, params_hash, status) VALUES ($1, $2, 'transcode', $1, 'ready')`, artifact, f.fileID); err != nil {
		t.Fatal(err)
	}
	for i, status := range []string{StatusReady, StatusCompleted, StatusRevoked, StatusDownloading} {
		d := f.fenceDownload(status+f.contentID, f.fileID, f.contentID, true)
		d.EpisodeID = fmt.Sprintf("%s-e%d", f.contentID, i)
		linked := &artifact
		if status == StatusDownloading {
			linked = nil // An original-quality download keeps no server file.
		}
		d.MediaFileID = f.episodeFile(t, d.EpisodeID)
		if err := f.repo.Create(ctx, d); err != nil {
			t.Fatal(err)
		}
		if _, err := f.pool.Exec(ctx, `UPDATE downloads SET status = $2, artifact_id = $3, updated_at = $4 WHERE id = $1`, d.ID, status, linked, cutoff.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	// sweep returns the statuses the device's downloads have afterwards.
	sweep := func(lastSeen time.Time) (statuses []string) {
		t.Helper()
		if _, err := f.pool.Exec(ctx, `UPDATE user_devices SET last_seen_at = $2 WHERE user_id = $1`, f.userID, lastSeen); err != nil {
			t.Fatal(err)
		}
		if _, err := f.repo.FailUnfinishedOnSignedOutDevices(ctx, cutoff); err != nil {
			t.Fatal(err)
		}
		rows, err := f.repo.ListManaged(ctx, f.userID, f.profileA, f.deviceA)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range rows {
			statuses = append(statuses, d.Status)
		}
		slices.Sort(statuses)
		return statuses
	}
	untouched := []string{StatusCompleted, StatusDownloading, StatusReady, StatusRevoked}
	if got := sweep(cutoff.Add(time.Hour)); !slices.Equal(got, untouched) {
		t.Fatalf("a device seen within the grace period has %v", got)
	}
	signOut := f.signIn(t, f.deviceA, "password")
	if got := sweep(cutoff.Add(-time.Hour)); !slices.Equal(got, untouched) {
		t.Fatalf("a signed-in device has %v", got)
	}
	signOut()
	if got, want := sweep(cutoff.Add(-time.Hour)), []string{StatusCompleted, StatusDownloading, StatusFailed, StatusRevoked}; !slices.Equal(got, want) {
		t.Fatalf("a signed-out device has %v, want %v", got, want)
	}
}
