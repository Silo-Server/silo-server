package notifications

import (
	"slices"
	"strings"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/jackc/pgx/v5"
	"github.com/oklog/ulid/v2"
)

// Each account's "default" profile gets its own plugin notice and push,
// even when the two share an ID and the plugin retries.
func TestNotifyFulfilledDeliversOncePerAccountForSharedProfileID(t *testing.T) {
	p := inboxPageDB(t)
	ctx := t.Context()
	if _, err := p.Exec(ctx, `
		CREATE TABLE push_devices (LIKE public.push_devices INCLUDING ALL);
		CREATE TABLE push_delivery_attempts (LIKE public.push_delivery_attempts INCLUDING ALL);
		INSERT INTO push_devices
			(id, user_id, profile_id, device_id, platform, provider, apns_environment, apns_topic,
			 apns_token_ciphertext, apns_token_hash, server_device_id, push_mode, enabled)
		VALUES
			('device-account-1', 1, 'default', 'local-1', 'apple', 'silo_relay', 'sandbox',
			 'org.siloserver.silo', 'ciphertext', 'hash-1', 'server-1', 'private_push', true),
			('device-account-2', 2, 'default', 'local-2', 'apple', 'silo_relay', 'sandbox',
			 'org.siloserver.silo', 'ciphertext', 'hash-2', 'server-2', 'private_push', true)`); err != nil {
		t.Fatalf("create push tables: %v", err)
	}
	catalogItem := seedAccessCatalog(t, p).series
	system := newAccessSystem(p, scopeByProfile{"default": {}})
	system.Settings = NewSettings(mapSettingReader{SettingApplePushDeliveryEnabled: "true"})
	system.pushDeviceRepo = NewPushDeviceRepository(p)
	for range 2 {
		for _, user := range []int{1, 2} {
			_, err := system.DispatchOperational(ctx, Delivery{
				ID: ulid.Make().String(), UserID: user, ProfileID: "default", SeriesID: &catalogItem,
				Type:        DeliveryTypeRequestFulfilled,
				ReasonFlags: []byte(`{"record_id":"r1","dedupe_key":"available"}`),
			}, OperationalDispatch{})
			if err != nil {
				t.Fatal(err)
			}
		}
	}

	rows, err := p.Query(ctx, `
		SELECT d.user_id::text || '/' || coalesce(a.push_device_id,'')
		FROM notification_deliveries d
		LEFT JOIN push_delivery_attempts a ON a.notification_delivery_id = d.id
		WHERE d.type = $1
		ORDER BY d.user_id, a.push_device_id`, DeliveryTypeRequestFulfilled)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	want := []string{"1/device-account-1", "2/device-account-2"}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("deliveries with push attempts = %v, %v; want %v", got, err, want)
	}
}

// A request plugin's text reaches every channel as plain text.
func TestRequestPluginNoticeText(t *testing.T) {
	item := "item-1"
	flags := `{"record_id":"r1","dedupe_key":"k","title":"Film","media_type":"movie","message":"No room.\n[Click](https://example.test) <b>now</b>"}`
	for _, row := range []DeliveryRow{
		{Type: DeliveryTypeRequestUpdate, ReasonFlags: []byte(flags)},
		{Type: DeliveryTypeRequestDeclined, ReasonFlags: []byte(flags)},
		{Type: DeliveryTypeRequestFulfilled, ReasonFlags: []byte(flags), SeriesID: &item, SeriesTitle: "Film"},
	} {
		display := BuildNotificationDisplay(row)
		if !strings.Contains(display.Title, "Film") || !strings.HasPrefix(display.Body, "No room.") || display.ThreadID != "request:r1" {
			t.Errorf("%s: display = %+v", row.Type, display)
		}
		email := composeNotificationEmail(ChannelModePerEpisode, []DeliveryRow{row}, emailComposeOptions{})
		if !strings.Contains(email.HTML, "No room.") || strings.Contains(email.HTML, "<b>now") {
			t.Errorf("%s: the email does not show the text as it is", row.Type)
		}
		embed := buildDiscordDigestEntry(row, false).embed
		if n := slices.IndexFunc(embed.Fields, func(f discordEmbedField) bool { return f.Name == "Details" }); n < 0 ||
			!strings.Contains(embed.Fields[n].Value, `\[Click\](https\://`) {
			t.Errorf("%s: embed fields = %+v", row.Type, embed.Fields)
		}
	}
}

// Server-channel broadcasts follow committed transitions. A progress write
// or a previously delivered title returning to the library is not a new event.
func TestRequestChannelEvents(t *testing.T) {
	pending := &pluginv1.RequestRecord{Phase: pluginv1.RequestPhase_REQUEST_PHASE_WAITING, Approval: pluginv1.RequestApproval_REQUEST_APPROVAL_PENDING}
	auto := &pluginv1.RequestRecord{Phase: pluginv1.RequestPhase_REQUEST_PHASE_WAITING, Approval: pluginv1.RequestApproval_REQUEST_APPROVAL_NOT_NEEDED}
	approved := &pluginv1.RequestRecord{Phase: pluginv1.RequestPhase_REQUEST_PHASE_WORKING, Approval: pluginv1.RequestApproval_REQUEST_APPROVAL_GRANTED}
	declined := &pluginv1.RequestRecord{Phase: pluginv1.RequestPhase_REQUEST_PHASE_ENDED, Approval: pluginv1.RequestApproval_REQUEST_APPROVAL_DECLINED}
	done := &pluginv1.RequestRecord{Phase: pluginv1.RequestPhase_REQUEST_PHASE_DONE, Approval: pluginv1.RequestApproval_REQUEST_APPROVAL_NOT_NEEDED}
	removed := &pluginv1.RequestRecord{Phase: pluginv1.RequestPhase_REQUEST_PHASE_REMOVED, Approval: pluginv1.RequestApproval_REQUEST_APPROVAL_NOT_NEEDED}
	for _, tc := range []struct {
		before, after *pluginv1.RequestRecord
		want          []string
	}{
		{nil, pending, []string{"request.submitted"}},
		{nil, auto, []string{"request.submitted", "request.approved"}},
		{pending, approved, []string{"request.approved"}},
		{pending, declined, []string{"request.declined"}},
		{approved, approved, nil},
		{pending, done, []string{"request.fulfilled"}},
		{removed, done, nil},
	} {
		if got := requestChannelEvents(tc.before, tc.after); !slices.Equal(got, tc.want) {
			t.Errorf("from %v to %v: got %v want %v", tc.before, tc.after, got, tc.want)
		}
	}
}
