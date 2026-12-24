package apiv2

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/notifications"
)

// Delivery IDs are ULIDs minted by internal/notifications (ulid.Make), not UUIDs.
const (
	notificationFixtureID = "01JZ8T7QK3VX2W4M5N6P7R8S9T"
	notificationOlderID   = "01JZ8T7QK3VX2W4M5N6P7R8S9S"
	notificationMissingID = "01JZ8T7QK3VX2W4M5N6P7R8SAV"
)

type fakeNotificationInbox struct {
	cutoff notifications.Cursor
	writes int
	patch  notifications.PreferencePatch
	empty  bool
	// series is the notified-series list; nil answers fixtureNotifiedSeries.
	series []notifications.NotifiedSeries
	// mutes and unmutes record the series each call named, as
	// account/profile/series.
	mutes, unmutes []string
	// manyMutes records each many-series call as
	// account/profile/muted/comma-joined series.
	manyMutes []string
}

// fixtureNotifiedSeries is a profile's notified-series list in service
// order: a series that notifies, one with an available episode to watch first,
// a series the viewer may not see, one the preferences silence, and a muted
// one.
func fixtureNotifiedSeries() []notifications.NotifiedSeries {
	nextUp := notifications.EpisodeKey(2, 9)
	day := func(n int) time.Time { return fixedTime().Add(time.Duration(n) * 24 * time.Hour) }
	latest := func(n int) *time.Time { t := day(n); return &t }
	on := notifications.ReasonFlags{NextUp: true}
	return []notifications.NotifiedSeries{
		{SeriesID: "series:andor", SeriesSortFields: notifications.SeriesSortFields{SortKey: "andor", Title: "Andor", Year: 2022, AddedAt: day(0), LatestEpisodeAddedAt: latest(3)}, Reasons: on, Active: on, NextExpectedEpisodeKey: &nextUp, CaughtUp: true},
		{SeriesID: "series:bear", SeriesSortFields: notifications.SeriesSortFields{SortKey: "bear", Title: "The Bear", Year: 2024, AddedAt: day(1), LatestEpisodeAddedAt: latest(5)}, Reasons: on, Active: on, NextExpectedEpisodeKey: &nextUp},
		{SeriesID: "series:hidden", SeriesSortFields: notifications.SeriesSortFields{SortKey: "hidden", Title: "Hidden", AddedAt: day(2)}, Reasons: on, Active: on, NextExpectedEpisodeKey: &nextUp, CaughtUp: true},
		{SeriesID: "series:slow-horses", SeriesSortFields: notifications.SeriesSortFields{SortKey: "slow horses", Title: "Slow Horses", Year: 2023, AddedAt: day(3), LatestEpisodeAddedAt: latest(1)}, Reasons: on, CaughtUp: true},
		{SeriesID: "series:wire", SeriesSortFields: notifications.SeriesSortFields{SortKey: "wire", Title: "The Wire", Year: 2002, AddedAt: day(4), LatestEpisodeAddedAt: latest(2)}, Reasons: on, Active: on, NextExpectedEpisodeKey: &nextUp, CaughtUp: true, Muted: true},
	}
}

// notificationNotASeriesID is an item the viewer may see that is no series.
const notificationNotASeriesID = "movie:heat-1995"

func (f *fakeNotificationInbox) MuteNotificationSeries(_ context.Context, userID int, profile, seriesID string) error {
	f.mutes = append(f.mutes, fmt.Sprintf("%d/%s/%s", userID, profile, seriesID))
	return nil
}

func (f *fakeNotificationInbox) UnmuteNotificationSeries(_ context.Context, userID int, profile, seriesID string) error {
	f.unmutes = append(f.unmutes, fmt.Sprintf("%d/%s/%s", userID, profile, seriesID))
	return nil
}

// SetNotificationSeriesMuted records each call as account/profile/muted/ids.
// Of the fixture series only the Wire starts muted, and the movie is no
// series.
func (f *fakeNotificationInbox) SetNotificationSeriesMuted(_ context.Context, userID int, profile string, seriesIDs []string, muted bool) (map[string]notifications.SeriesMuteOutcome, error) {
	f.manyMutes = append(f.manyMutes, fmt.Sprintf("%d/%s/%t/%s", userID, profile, muted, strings.Join(seriesIDs, ",")))
	out := make(map[string]notifications.SeriesMuteOutcome, len(seriesIDs))
	for _, id := range seriesIDs {
		switch {
		case muted && id == notificationNotASeriesID:
			out[id] = notifications.SeriesMuteNotFound
		case muted == (id == "series:wire"):
			out[id] = notifications.SeriesMuteUnchanged
		default:
			out[id] = notifications.SeriesMuteApplied
		}
	}
	return out, nil
}

func (f *fakeNotificationInbox) ListNotifiedSeries(context.Context, int, string) ([]notifications.NotifiedSeries, error) {
	if f.series == nil {
		return fixtureNotifiedSeries(), nil
	}
	return f.series, nil
}

func fixtureNotificationInbox() *fakeNotificationInbox {
	return &fakeNotificationInbox{cutoff: notifications.Cursor{CreatedAt: fixedTime().Add(123 * time.Microsecond), ID: notificationFixtureID}}
}
func (*fakeNotificationInbox) NotificationCapabilities(context.Context) handlers.NotificationCapabilitiesView {
	var out handlers.NotificationCapabilitiesView
	_ = json.Unmarshal([]byte(`{"in_app":{"enabled":true},"apple_push":{"available":false,"provider":"off","supported_modes":["in_app_only"]},"android_push":{"available":false,"provider":"off","supported_modes":["in_app_only"]},"web_push":{"available":false},"webhooks":{"available":false,"max_per_profile":0,"supported_types":[]},"email":{"available":false,"modes":[],"digest_hour":0},"discord":{"available":false,"modes":[],"digest_hour":0}}`), &out)
	return out
}
func (f *fakeNotificationInbox) row(profile string) notifications.DeliveryRowPayload {
	return notifications.DeliveryRowPayload{ID: notificationFixtureID, Type: "request.approved", ProfileID: profile, CreatedAt: f.cutoff.CreatedAt, ReasonFlags: json.RawMessage(`{"request_id":"request-1"}`)}
}
func (f *fakeNotificationInbox) ListNotificationInbox(_ context.Context, _ int, profile string, _ bool, _ int, before, through *notifications.Cursor) (handlers.NotificationInboxPageView, error) {
	boundary := f.cutoff
	rows := []notifications.DeliveryRowPayload{f.row(profile)}
	return handlers.NotificationInboxPageView{Items: rows, Through: boundary, More: before == nil && !f.empty}, nil
}
func (f *fakeNotificationInbox) SyncNotificationInbox(_ context.Context, _ int, profile string, _ int, _ *notifications.Cursor) ([]notifications.DeliveryRowPayload, bool, int, error) {
	return []notifications.DeliveryRowPayload{f.row(profile)}, false, 1, nil
}
func (f *fakeNotificationInbox) GetNotificationInboxItem(_ context.Context, _ int, profile, id string) (notifications.DeliveryRowPayload, error) {
	return f.row(profile), nil
}
func (*fakeNotificationInbox) NotificationUnreadCount(context.Context, int, string) (int, error) {
	return 1, nil
}
func (f *fakeNotificationInbox) MarkNotificationRead(context.Context, int, string, string) error {
	f.writes++
	return nil
}
func (f *fakeNotificationInbox) MarkNotificationsReadBatch(_ context.Context, _ int, _ string, ids []string) (int, error) {
	panic("unused")
}
func (f *fakeNotificationInbox) MarkNotificationInboxThrough(_ context.Context, _ int, _ string, through notifications.Cursor) error {
	f.cutoff = through
	f.writes++
	return nil
}
func (*fakeNotificationInbox) NotificationPreferences(_ context.Context, userID int, profile string) (notifications.Preferences, error) {
	return notifications.DefaultPreferences(userID, profile), nil
}
func (f *fakeNotificationInbox) PatchNotificationPreferences(_ context.Context, userID int, profile string, patch notifications.PreferencePatch) (notifications.Preferences, error) {
	f.patch = patch
	f.writes++
	p := notifications.DefaultPreferences(userID, profile)
	if patch.Enabled != nil {
		p.Enabled = *patch.Enabled
	}
	return p, nil
}
func (f *fakeNotificationInbox) NotificationPushDisplay(_ context.Context, _ int, profile, id string) (notifications.NotificationDisplay, error) {
	return notifications.BuildNotificationDisplay(notifications.DeliveryRow{Delivery: notifications.Delivery{ID: id, Type: "request.approved", ReasonFlags: json.RawMessage(`{"request_id":"request-1"}`)}}), nil
}

func TestNotificationDisplayCredentialScope(t *testing.T) {
	deps := pilotDeps(nil, nil)
	deps.NotificationInbox = fixtureNotificationInbox()
	claims := map[string]*auth.Claims{
		"display": {UserID: 1, Role: "user", SessionID: "live", ProfileID: "p-owner", TokenType: auth.TokenTypeApplePushDisplay},
		"revoked": {UserID: 1, Role: "user", SessionID: "dead", ProfileID: "p-owner", TokenType: auth.TokenTypeApplePushDisplay},
		"deleted": {UserID: 1, Role: "user", SessionID: "live", ProfileID: "p-gone", TokenType: auth.TokenTypeApplePushDisplay},
	}
	deps.Auth = apimw.NewAuthMiddleware(fakeTokens{claims}, fakeSessions{map[string]string{"live": "user"}}, nil, nil)
	h := NewHandler(deps)
	displayPath := Prefix + "/notifications/push/apple/display/" + notificationFixtureID
	for _, tc := range []struct {
		name, path, token string
		status            int
	}{
		{"bound profile overrides header", displayPath, "display", 200},
		{"revoked session", displayPath, "revoked", 401},
		{"deleted profile", displayPath, "deleted", 404},
		{"inbox disallows display token", Prefix + "/notifications", "display", 401},
		{"query credential disallowed", displayPath + "?token=display", "", 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(t, h, http.MethodGet, tc.path, "", with(bearer(tc.token), "X-Profile-Id", "p-other"))
			if rec.Code != tc.status {
				t.Fatalf("%d: %s", rec.Code, rec.Body.String())
			}
		})
	}
}
