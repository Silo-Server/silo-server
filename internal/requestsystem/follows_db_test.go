package requestsystem_test

import (
	"context"
	"errors"
	"testing"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
)

func TestFollowingActivePluginRecordsDB(t *testing.T) {
	ctx := t.Context()
	w := newWorld(t)
	requester, follower := w.person(basic()), w.person(basic())
	other := w.profile(follower.AccountID, basic())
	record := w.new(requester, request(waiting))
	target := mediarequests.FollowTarget{MediaType: "movie", TMDBID: 1}
	w.exec("UPDATE request_system_settings SET plugin_id=$1, capability_id=$2", w.owner.PluginID, w.owner.CapabilityID)
	t.Cleanup(func() {
		if _, err := w.pool.Exec(context.Background(), "UPDATE request_system_settings SET plugin_id=DEFAULT, capability_id=DEFAULT WHERE plugin_id=$1", w.owner.PluginID); err != nil {
			t.Error(err)
		}
	})
	check := func(person requestsystem.Person, want bool) {
		t.Helper()
		got, err := w.store.Followed(ctx, w.owner, person, []string{record.Id})
		if err != nil || got[record.Id] != want {
			t.Fatalf("following = %v, %v; want %t", got, err, want)
		}
	}
	for range 2 {
		if err := w.store.SetFollow(ctx, w.owner, follower, target, record.Id); err != nil {
			t.Fatal(err)
		}
	}
	check(follower, true)
	check(other, false)
	if err := w.store.SetFollow(ctx, w.owner, follower, target, ""); err != nil {
		t.Fatal(err)
	}
	check(follower, false)
	w.exec("UPDATE request_system_settings SET plugin_id=DEFAULT, capability_id=DEFAULT")
	if err := w.store.SetFollow(ctx, w.owner, follower, target, record.Id); !errors.Is(err, mediarequests.ErrInvalidState) {
		t.Fatalf("inactive plugin accepted a follow: %v", err)
	}
	w.exec("UPDATE request_system_settings SET plugin_id=$1, capability_id=$2", w.owner.PluginID, w.owner.CapabilityID)
	w.must(w.act(requester, cancel, record), updating(with(record, ended)))
	if err := w.store.SetFollow(ctx, w.owner, follower, target, record.Id); !errors.Is(err, mediarequests.ErrInvalidState) {
		t.Fatalf("closed record accepted a follow: %v", err)
	}
	check(follower, false)
}
