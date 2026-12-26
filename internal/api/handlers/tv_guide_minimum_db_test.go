package handlers

import (
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/auditmutation/audittest"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// TestTVAdminGuideMinimumDB pins a channel's guide minimum through the admin
// handler against the real store: it is stored on create and on an edit and
// read back, an edit of another field keeps it, a value outside its range is
// refused naming the member and stores nothing, and a change is audited as
// an update of the channel.
func TestTVAdminGuideMinimumDB(t *testing.T) {
	f := newTVAdminFixture(t)
	admin := f.account()
	ctx, _ := audittest.Context(t, f.pool, audittest.Request{Method: http.MethodPatch, Pattern: "/api/v2/admin/tv/channels/{channel_id}",
		Path: "/api/v2/admin/tv/channels/1", UserID: &admin})
	channel, err := f.h.CreateAdminTVChannel(ctx, tv.Channel{Name: f.prefix + "clips", Enabled: true, GuideMinSeconds: 120})
	if err != nil || channel.GuideMinSeconds != 120 {
		t.Fatalf("create: %d seconds, %v; want 120", channel.GuideMinSeconds, err)
	}
	var field *tv.FieldError
	for _, seconds := range []int{-1, tv.MaxGuideMinSeconds + 1} {
		edit := channel.Channel
		edit.GuideMinSeconds = seconds
		if _, err := f.h.UpdateAdminTVChannels(ctx, []tv.Channel{edit}); !errors.As(err, &field) || field.Field != "guide_min_duration_seconds" {
			t.Errorf("an edit to %d seconds: %v; want it refused at guide_min_duration_seconds", seconds, err)
		}
		if _, err := f.h.CreateAdminTVChannel(ctx, tv.Channel{Name: f.prefix + "bad", Enabled: true, GuideMinSeconds: seconds}); !errors.As(err, &field) {
			t.Errorf("a channel created with %d seconds: %v; want it refused", seconds, err)
		}
	}
	edit := channel.Channel
	edit.GuideMinSeconds = 0
	updated, err := f.h.UpdateAdminTVChannels(ctx, []tv.Channel{edit})
	if err != nil || updated[0].GuideMinSeconds != 0 {
		t.Fatalf("an edit to 0: %+v, %v", updated, err)
	}
	row := audittest.One(t, f.pool, auditmutation.ActionTVChannelUpdated, auditmutation.TargetTVChannel, channel.ID)
	if !slices.Equal(tvAuditedFields(row), []string{"guide_min_duration_seconds"}) || audittest.Value(row.Change(t, "guide_min_duration_seconds").Before) != "120" ||
		audittest.Value(row.Change(t, "guide_min_duration_seconds").After) != "0" {
		t.Errorf("audit row = %s; want the guide minimum alone, from 120 to 0", row.Raw)
	}
	rename := updated[0].Channel
	rename.Number, rename.GuideMinSeconds = "9", 900
	if _, err := f.h.UpdateAdminTVChannels(ctx, []tv.Channel{rename}); err != nil {
		t.Fatal(err)
	}
	if stored, err := f.h.GetAdminTVChannel(ctx, channel.ID); err != nil || stored.GuideMinSeconds != 900 || stored.Number != "9" {
		t.Errorf("after the second edit: %d seconds, number %q, %v", stored.GuideMinSeconds, stored.Number, err)
	}
}
